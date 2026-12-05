// Package phonebind is the composition seam for the Retell-backed phone
// provider and the Telnyx-backed number supply. It is the only shadwayd package
// that imports providers/phone and holds the Telnyx account credentials, so both
// vendors stay confined here while the rest of the service works against the
// provisioning, channel, and storage ports.
//
// It assembles the provider over an app-backed call store, exposes the
// provider's channel Descriptor for binding, drives phone_number provisioning
// (buy at Telnyx, import into Retell), and runs the per-agent convergence loop
// that draws numbers from the org pool and binds them to agents.
package phonebind

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind/telnyxsupply"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ResourceType and ProviderName name the managed resource and its internal
// provider, matching the entitlements catalog's ExecutionResourceType for the
// phone add-on. The composition root registers the provisioner under them.
const (
	ResourceType = "phone_number"
	ProviderName = "phone"
)

// defaultQuarantine is how long a detached number cools down before it may be
// reused, when the deployment sets no explicit window. A phone number is a
// durable identity — a callback can arrive after the agent that used it is gone
// — so reuse is deliberately not immediate.
const defaultQuarantine = 24 * time.Hour

// numberSupply is the Telnyx number-provisioning surface the provisioner needs,
// narrowed so tests can fake it without HTTP.
type numberSupply interface {
	Search(ctx context.Context, country, areaCode string) ([]telnyxsupply.AvailableNumber, error)
	Purchase(ctx context.Context, e164 string) (telnyxsupply.PurchasedNumber, error)
	FindOwnedByE164(ctx context.Context, e164 string) (telnyxsupply.PurchasedNumber, error)
	OrderStatus(ctx context.Context, orderID string) (string, error)
	Release(ctx context.Context, id string) error
	Offers(ctx context.Context, q telnyxsupply.OfferQuery) ([]telnyxsupply.Offer, error)
	SetCallerName(ctx context.Context, id, name string) error
}

// Config is the deployment material the phone binding needs — project-level, set
// once at startup, never per task.
type Config struct {
	RetellAPIKey      string
	RetellBaseURL     string
	VoiceAgentID      string
	VoiceAgentVersion int

	TelnyxAPIKey             string
	TelnyxConnectionID       string
	TelnyxMessagingProfileID string
	TelnyxBaseURL            string

	SIPTerminationURI string
	SIPUsername       string
	SIPPassword       string

	// QuarantineWindow overrides defaultQuarantine.
	QuarantineWindow time.Duration
	// PublicBaseURL is this deployment's externally reachable base URL; imported
	// numbers point their inbound webhook at PublicBaseURL + /ingress/phone/inbound.
	PublicBaseURL string
}

// Deps are the binding's collaborators.
type Deps struct {
	Store        *storage.Store
	Cipher       *secrets.Cipher
	Clock        shadway.Clock
	Provisioning *provisioning.Service
	Config       Config
	// Tools is the activated action vocabulary of every configured managed provider,
	// the universe a live call's tool manifest is compiled from. The app gathers it
	// from the managed-capability catalog; empty offers only the phone provider's own
	// non-recursive actions.
	Tools []shadway.ActionSpec
	// Logger receives the call record's diagnostics; nil uses slog.Default.
	Logger *slog.Logger
}

// Binding is the assembled phone provider plus its provisioner, pool, and
// convergence loop.
type Binding struct {
	provider          *phone.Provider
	provisioner       *Provisioner
	pool              *Pool
	converger         *Converger
	opDriver          *OpDriver
	store             *storage.Store
	clock             shadway.Clock
	recorder          *CallRecorder
	voiceAgentID      string
	voiceAgentVersion int
}

// New assembles the phone binding. It fails if the provider or Telnyx client
// cannot be built (a missing dependency is a wiring bug, not a runtime
// condition).
func New(d Deps) (*Binding, error) {
	if d.Store == nil || d.Cipher == nil {
		return nil, fmt.Errorf("phonebind: Store and Cipher are required")
	}
	if d.Provisioning == nil {
		return nil, fmt.Errorf("phonebind: Provisioning service is required")
	}
	supply, err := telnyxsupply.New(telnyxsupply.Config{
		APIKey: d.Config.TelnyxAPIKey, ConnectionID: d.Config.TelnyxConnectionID,
		MessagingProfileID: d.Config.TelnyxMessagingProfileID, BaseURL: d.Config.TelnyxBaseURL,
	})
	if err != nil {
		return nil, fmt.Errorf("phonebind: build telnyx client: %w", err)
	}
	manifest := newToolManifest(d.Tools)
	p, err := phone.New(phone.Config{
		APIKey:            d.Config.RetellAPIKey,
		BaseURL:           d.Config.RetellBaseURL,
		VoiceAgentID:      d.Config.VoiceAgentID,
		VoiceAgentVersion: d.Config.VoiceAgentVersion,
		SIPHeaders:        outboundSIPHeaders(d.Config),
		Store:             &callStore{store: d.Store, manifest: manifest},
		Clock:             d.Clock,
	})
	if err != nil {
		return nil, fmt.Errorf("phonebind: build provider: %w", err)
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	recorder := NewCallRecorder(d.Store, d.Clock, logger)
	p.SetCallObserver(recorder)

	quarantine := d.Config.QuarantineWindow
	if quarantine <= 0 {
		quarantine = defaultQuarantine
	}
	prov := &Provisioner{
		provider: p, supply: supply, store: d.Store, clock: d.Clock, cfg: d.Config,
	}
	pool := &Pool{
		provider: p, store: d.Store, provisioning: d.Provisioning, clock: d.Clock,
		voiceAgentID: d.Config.VoiceAgentID, voiceAgentVersion: d.Config.VoiceAgentVersion,
		quarantine: quarantine,
	}
	return &Binding{
		provider:          p,
		provisioner:       prov,
		pool:              pool,
		converger:         &Converger{pool: pool, store: d.Store, clock: d.Clock},
		opDriver:          NewOpDriver(d.Store, p.LiveControl(), manifest, d.Clock),
		store:             d.Store,
		clock:             d.Clock,
		recorder:          recorder,
		voiceAgentID:      d.Config.VoiceAgentID,
		voiceAgentVersion: d.Config.VoiceAgentVersion,
	}, nil
}

// outboundSIPHeaders is the vendor knowledge the phone provider deliberately
// does not hold: Telnyx credential-authenticated trunks require the username in
// an X-Telnyx-Username header on every outbound INVITE, or the trunk rejects
// the call as telephony_provider_permission_denied.
func outboundSIPHeaders(cfg Config) map[string]string {
	if cfg.SIPUsername == "" {
		return nil
	}
	return map[string]string{"X-Telnyx-Username": cfg.SIPUsername}
}

// Descriptor is the provider's channel contract, for provider.Bind.
func (b *Binding) Descriptor() provider.Descriptor { return b.provider.Descriptor() }

// Provisioner drives phone_number resources.
func (b *Binding) Provisioner() *Provisioner { return b.provisioner }

// Converger reconciles agents' desired phone capability with the number pool.
func (b *Binding) Converger() *Converger { return b.converger }

// OperationDriver is the event-mode driver that advances placed calls as durable
// operations, for registration with the operation runner and ingest service.
func (b *Binding) OperationDriver() *OpDriver { return b.opDriver }

// Monitor exposes the person-facing live-call controls: listen, take over,
// end, and pass Shadway a note.
func (b *Binding) Monitor() phone.Monitor { return b.provider.Monitor() }

// LiveControl exposes the provider's read surface to ingress reconciliation.
func (b *Binding) LiveControl() phone.LiveControl { return b.provider.LiveControl() }

// CallRecords is the vendor's copy of finished calls, for deleting the ones
// nobody agreed to record.
func (b *Binding) CallRecords() phone.CallRecords { return b.provider.CallRecords() }

// ProvisionNumber buys and imports a number into the org pool, unassigned. It is
// the public create-resource path; quota is the tenant's number ceiling (0 =
// unmetered) and a tenant at its ceiling gets [ErrQuotaExceeded]. A non-empty
// e164 adopts that exact already-owned number instead of searching for one.
func (b *Binding) ProvisionNumber(ctx context.Context, orgID, mode, country, areaCode, e164 string, quota int) (storage.PhoneNumber, error) {
	return b.pool.Provision(ctx, orgID, mode, provisionAttrs{Country: country, AreaCode: areaCode, E164: e164}, quota)
}

// ReleaseNumber permanently returns a number to Telnyx. It returns [ErrInUse]
// when the number is still assigned or pinned by an active mandate.
func (b *Binding) ReleaseNumber(ctx context.Context, orgID, mode, id string) (storage.PhoneNumber, error) {
	return b.pool.Release(ctx, orgID, mode, id)
}

// Vocabulary is the phone action vocabulary the catalog activates from.
func Vocabulary() shadway.Vocabulary { return phone.Actions }

// ManagedActions is the subset of phone actions whose execution is enabled this
// milestone.
func ManagedActions() []string { return []string{phone.ActionCall, phone.ActionGetCall} }
