// Package provisioning manages the provider-side resources Shadway operates on
// a tenant's behalf: inboxes, browser capacity, phone numbers, calling
// configuration, and SMS senders. Customers never see providers; they select
// capabilities, and this package assigns and operates the backing resources.
//
// The package owns the resource state machine (provisioning, active, suspended,
// failed, releasing, released) and drives it through the Provisioner port each
// provider module implements. Provider identifiers and credentials exist in the
// clear only inside a single operation: at rest they are AES-256-GCM ciphertext
// bound to the exact org, mode, row, and column that may use them.
//
// Every operation is idempotent. Provision is keyed by a caller idempotency key
// so a replay finds its original row; the provider-facing calls are keyed by
// the resource id, which each Provisioner must treat as its dedupe key. The
// Reconciler re-drives work stranded in an in-flight status by a crash.
package provisioning

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrNoProvisioner marks a resource type no registered provider backs. The
// create path fails closed on it rather than parking a row nothing can drive.
var ErrNoProvisioner = errors.New("provisioning: no provisioner registered")

// ErrPending is how a provisioner reports that a Provision or Repair started a
// provider operation that has not settled yet — a domain awaiting DNS
// verification, an OAuth connection awaiting the user's consent. The provisioner
// returns whatever partial Resource it has (a domain id, the DNS records, a
// sealed connect URL) alongside this error; the service seals that state, parks
// the row in status provisioning with the reason in last_error, and returns nil.
// The reconciler then re-drives the row until the provider settles it active or
// failed. It is a value, not an outcome to log-and-fail on.
var ErrPending = errors.New("provisioning: resource operation pending")

// Webhook is the inbound delivery target a provisioner configures on the
// provider during provisioning, so external events flow without a manual step.
// An empty URL means this deployment has no public ingress yet; the provisioner
// then skips webhook configuration and reports WebhookConfigured false.
type Webhook struct {
	URL    string
	Secret string
}

// ProvisionRequest asks a provisioner to create (or find, on retry) the
// provider-side resource for one managed-resource row. ResourceID is the dedupe
// key: a provisioner must return the same provider resource for the same id,
// never a second one.
type ProvisionRequest struct {
	OrgID        string
	Mode         string
	ResourceID   string
	ResourceType string
	Attributes   []byte
	Webhook      Webhook
}

// Resource is what a provisioner hands back: the sensitive provider identity
// and credentials (sealed before storage), non-sensitive attributes safe to
// store in the clear, and what the operation cost us.
type Resource struct {
	ExternalRef       string
	Credentials       []byte
	Attributes        []byte
	WebhookConfigured bool
	Cost              *Cost
}

// Cost is a charge the provider levied for an operation. OperationID is the
// provider-side identity of the charge when the provisioner knows one; left
// empty, the service derives a stable id from the operation, which is correct
// for retries of the same operation but cannot distinguish repeated reassigns —
// provisioners that can be reassigned should supply their own.
type Cost struct {
	OperationID  string
	Kind         string
	AmountMicros int64
	Currency     string
}

// Handle identifies an existing provider-side resource for suspend, repair, and
// release calls. ExternalRef and Credentials are the decrypted values; they
// live only for the duration of the call. Attributes are the row's current
// non-secret attributes, so a Repair can merge a refreshed status into them
// without losing what provisioning recorded.
type Handle struct {
	OrgID        string
	Mode         string
	ResourceID   string
	ResourceType string
	ExternalRef  string
	Credentials  []byte
	Attributes   []byte
}

// Provisioner is the port a provider module implements to let Shadway operate
// its resources. Every method must be idempotent under the request's
// ResourceID: a crash-replayed call must converge on the same provider state,
// and Release of an unknown or already-released resource must succeed.
//
// Provision and Repair may report an operation that has not settled by returning
// a partial Resource together with ErrPending; the service parks the row in
// provisioning and the reconciler re-drives it. Any other error settles the row
// failed.
type Provisioner interface {
	Provision(ctx context.Context, req ProvisionRequest) (Resource, error)
	Suspend(ctx context.Context, h Handle) error
	Repair(ctx context.Context, h Handle) (Resource, error)
	Release(ctx context.Context, h Handle) error
}

// Registry maps resource types to the provisioner (and internal provider name)
// that backs them. The composition root registers what the binary ships, the
// same pattern the model driver registry uses.
type Registry struct {
	mu     sync.RWMutex
	byType map[string]registration
}

type registration struct {
	provider    string
	provisioner Provisioner
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{byType: make(map[string]registration)}
}

// Register binds a resource type to a provisioner under an internal provider
// name. The name is recorded on rows for operators and cost records; it never
// reaches the public API.
func (r *Registry) Register(resourceType, provider string, p Provisioner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byType[resourceType] = registration{provider: provider, provisioner: p}
}

func (r *Registry) lookup(resourceType string) (registration, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	reg, ok := r.byType[resourceType]
	if !ok {
		return registration{}, fmt.Errorf("%w for resource type %q", ErrNoProvisioner, resourceType)
	}
	return reg, nil
}

// Store is the persistence the service needs — implemented by *storage.Store,
// narrowed so the state-machine tests can run against a fake.
type Store interface {
	CreateManagedResource(ctx context.Context, n storage.NewManagedResource) (storage.ManagedResource, error)
	GetManagedResource(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error)
	BeginManagedResourceOp(ctx context.Context, id, orgID, mode, inflight string, from []string) (storage.ManagedResource, error)
	SettleManagedResource(ctx context.Context, id, orgID, mode string, set storage.ManagedResourceSettlement) (storage.ManagedResource, error)
	ClaimStalledManagedResources(ctx context.Context, staleBefore time.Time, batch int32) ([]storage.ManagedResource, error)
	RecordProviderCost(ctx context.Context, c storage.ProviderCost) error
}

// Deps are the service's collaborators.
type Deps struct {
	Store    Store
	Cipher   *secrets.Cipher
	Registry *Registry
	Clock    shadway.Clock
	Logger   *slog.Logger

	// WebhookBaseURL is the public base URL provider webhooks should target
	// (e.g. https://api.shadway.com). Empty disables automatic webhook
	// configuration, which a deployment without public ingress needs.
	WebhookBaseURL string

	// OnActive runs after a resource settles active, on provision and on
	// repair. The source catalog uses it to record the evidence source a
	// connection exposes. Nil means nothing runs. An error is logged, not
	// returned: the resource is active whether or not its source was
	// recorded, and the next repair runs the hook again.
	OnActive func(ctx context.Context, row storage.ManagedResource) error
}

// Service drives the managed-resource state machine. It is the only code that
// opens the encrypted provider fields, and it opens them only for the duration
// of one provider call.
type Service struct {
	store       Store
	cipher      *secrets.Cipher
	registry    *Registry
	clock       shadway.Clock
	log         *slog.Logger
	webhookBase string
	onActive    func(ctx context.Context, row storage.ManagedResource) error
}

// NewService builds the provisioning service.
func NewService(d Deps) *Service {
	return &Service{
		store: d.Store, cipher: d.Cipher, registry: d.Registry,
		clock: d.Clock, log: d.Logger, webhookBase: d.WebhookBaseURL, onActive: d.OnActive,
	}
}

// notifyActive runs the OnActive hook for a row that settled active.
func (s *Service) notifyActive(ctx context.Context, row storage.ManagedResource) {
	if s.onActive == nil {
		return
	}
	if err := s.onActive(ctx, row); err != nil {
		s.log.Warn("provisioning: on-active hook failed", "resource", row.ID, "type", row.ResourceType, "err", err)
	}
}

// ProvisionSpec asks for one resource of a type. The idempotency key scopes the
// request: a replay with the same key returns the original resource.
type ProvisionSpec struct {
	ResourceType   string
	IdempotencyKey string
	Attributes     []byte
}

// Provision assigns a provider-side resource to a tenant scope. A replayed
// request returns the existing row in whatever state it reached — it never
// creates or drives a second provider resource. A fresh row is driven to
// completion synchronously: active on success, failed (with the error recorded)
// on provider rejection.
func (s *Service) Provision(ctx context.Context, orgID, mode string, spec ProvisionSpec) (storage.ManagedResource, error) {
	reg, err := s.registry.lookup(spec.ResourceType)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	row, err := s.store.CreateManagedResource(ctx, storage.NewManagedResource{
		OrgID: orgID, Mode: mode, ResourceType: spec.ResourceType,
		Provider: reg.provider, IdempotencyKey: spec.IdempotencyKey, Attributes: spec.Attributes,
	})
	if err != nil {
		return storage.ManagedResource{}, err
	}
	// A row someone already drove (or is driving) is returned as-is: OpAttempts
	// is stamped by every claim, so zero means this create just opened it. The
	// residual race — two concurrent firsts — is safe because provisioners
	// dedupe on the resource id.
	if row.Status != storage.ResourceProvisioning || row.OpAttempts > 0 {
		return row, nil
	}
	claimed, err := s.store.BeginManagedResourceOp(ctx, row.ID, orgID, mode,
		storage.ResourceProvisioning, []string{storage.ResourceProvisioning})
	if err != nil {
		return storage.ManagedResource{}, err
	}
	return s.driveProvision(ctx, claimed)
}

// Suspend takes an active resource out of service at the provider, keeping its
// identity and credentials so repair can bring it back. Suspending an already
// suspended resource is a no-op.
func (s *Service) Suspend(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error) {
	row, err := s.store.GetManagedResource(ctx, id, orgID, mode)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	if row.Status == storage.ResourceSuspended {
		return row, nil
	}
	if row.Status != storage.ResourceActive {
		return storage.ManagedResource{}, fmt.Errorf("%w: resource %s is %s", storage.ErrInvalidResourceState, id, row.Status)
	}
	reg, err := s.registry.lookup(row.ResourceType)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	h, err := s.handle(row)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	// Provider call before the row update: a crash in between leaves the row
	// active over a provider-suspended resource, and retrying converges because
	// Suspend is idempotent.
	if err := reg.provisioner.Suspend(ctx, h); err != nil {
		return storage.ManagedResource{}, fmt.Errorf("provisioning: suspend %s: %w", id, err)
	}
	return s.settleKeeping(ctx, row, storage.ResourceSuspended, "")
}

// Repair re-drives a resource toward active. A failed provision retries from
// scratch; a suspended or failed resource with a provider identity is repaired
// in place, which is also how a suspension is lifted.
func (s *Service) Repair(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error) {
	row, err := s.store.BeginManagedResourceOp(ctx, id, orgID, mode, storage.ResourceProvisioning,
		[]string{storage.ResourceFailed, storage.ResourceSuspended, storage.ResourceProvisioning})
	if err != nil {
		return storage.ManagedResource{}, err
	}
	return s.driveRepair(ctx, row)
}

// Release returns the provider-side resource and drops the stored credentials.
// It is safe from any non-terminal state, including a half-provisioned row an
// operator abandons. A provider failure leaves the row in releasing for the
// reconciler to retry — a release must eventually happen, or we keep paying.
func (s *Service) Release(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error) {
	row, err := s.store.GetManagedResource(ctx, id, orgID, mode)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	if row.Status == storage.ResourceReleased {
		return row, nil
	}
	row, err = s.store.BeginManagedResourceOp(ctx, id, orgID, mode, storage.ResourceReleasing,
		[]string{storage.ResourceProvisioning, storage.ResourceActive, storage.ResourceSuspended,
			storage.ResourceFailed, storage.ResourceReleasing})
	if err != nil {
		return storage.ManagedResource{}, err
	}
	return s.driveRelease(ctx, row)
}

// Reassign releases the provider-side resource and provisions a replacement
// under the same row, keeping the customer-visible assignment stable while the
// provider identity changes — the fix for a resource the provider has broken.
func (s *Service) Reassign(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error) {
	row, err := s.store.BeginManagedResourceOp(ctx, id, orgID, mode, storage.ResourceProvisioning,
		[]string{storage.ResourceActive, storage.ResourceSuspended, storage.ResourceFailed})
	if err != nil {
		return storage.ManagedResource{}, err
	}
	reg, err := s.registry.lookup(row.ResourceType)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	h, err := s.handle(row)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	if h.ExternalRef != "" {
		if err := reg.provisioner.Release(ctx, h); err != nil {
			settled, settleErr := s.settleFailure(ctx, row, storage.ResourceFailed, err)
			if settleErr != nil {
				return storage.ManagedResource{}, settleErr
			}
			return settled, fmt.Errorf("provisioning: reassign %s: release old resource: %w", id, err)
		}
	}
	return s.driveProvision(ctx, row)
}

// OpenCredentials decrypts a resource's stored credential payload for an operator
// command — the one place credentials leave the cipher outside a provider call.
// It backs `resources connect-url`, which prints a pending mailbox's one-time
// OAuth link (deliberately kept out of the operator-visible attributes). Returns
// nil when the resource carries no credentials.
func (s *Service) OpenCredentials(ctx context.Context, id, orgID, mode string) ([]byte, error) {
	row, err := s.store.GetManagedResource(ctx, id, orgID, mode)
	if err != nil {
		return nil, err
	}
	if len(row.CredentialsCiphertext) == 0 {
		return nil, nil
	}
	creds, err := s.cipher.OpenFor(s.purpose(row, "credentials"), row.CredentialsCiphertext)
	if err != nil {
		return nil, fmt.Errorf("provisioning: open credentials for %s: %w", id, err)
	}
	return creds, nil
}

// redrive is the reconciler's entry: continue whatever in-flight operation the
// claimed row carries.
func (s *Service) redrive(ctx context.Context, row storage.ManagedResource) (storage.ManagedResource, error) {
	switch row.Status {
	case storage.ResourceProvisioning:
		return s.driveRepair(ctx, row)
	case storage.ResourceReleasing:
		return s.driveRelease(ctx, row)
	default:
		return storage.ManagedResource{}, fmt.Errorf("provisioning: redrive %s: status %s is not in-flight", row.ID, row.Status)
	}
}

// driveProvision runs the provider Provision call for a claimed row and settles
// the outcome.
func (s *Service) driveProvision(ctx context.Context, row storage.ManagedResource) (storage.ManagedResource, error) {
	reg, err := s.registry.lookup(row.ResourceType)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	req := ProvisionRequest{
		OrgID: row.OrgID, Mode: row.Mode, ResourceID: row.ID,
		ResourceType: row.ResourceType, Attributes: row.Attributes,
	}
	var webhookSecret string
	if s.webhookBase != "" {
		webhookSecret, err = mintWebhookSecret()
		if err != nil {
			return storage.ManagedResource{}, err
		}
		req.Webhook = Webhook{
			URL:    s.webhookBase + "/ingress/" + reg.provider,
			Secret: webhookSecret,
		}
	}
	res, err := reg.provisioner.Provision(ctx, req)
	if err != nil && !errors.Is(err, ErrPending) {
		settled, settleErr := s.settleFailure(ctx, row, storage.ResourceFailed, err)
		if settleErr != nil {
			return storage.ManagedResource{}, settleErr
		}
		return settled, fmt.Errorf("provisioning: provision %s: %w", row.ID, err)
	}
	set, sealErr := s.sealResource(row, res, webhookSecret)
	if sealErr != nil {
		return storage.ManagedResource{}, sealErr
	}
	if errors.Is(err, ErrPending) {
		// A partial provider resource: park it in provisioning with the reason so
		// the reconciler polls it forward. No cost is recorded until it settles.
		set.Status = storage.ResourceProvisioning
		set.LastError = err.Error()
		return s.store.SettleManagedResource(ctx, row.ID, row.OrgID, row.Mode, set)
	}
	set.Status = storage.ResourceActive
	settled, err := s.store.SettleManagedResource(ctx, row.ID, row.OrgID, row.Mode, set)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	s.recordCost(ctx, settled, "provision", res.Cost)
	s.notifyActive(ctx, settled)
	return settled, nil
}

// sealResource turns a provider Resource into a settlement with its sensitive
// fields sealed to this row's scope, leaving Status and LastError for the caller
// to set. A fresh webhook secret is sealed only when the provider actually
// configured the webhook.
func (s *Service) sealResource(row storage.ManagedResource, res Resource, webhookSecret string) (storage.ManagedResourceSettlement, error) {
	set := storage.ManagedResourceSettlement{
		WebhookConfigured: res.WebhookConfigured,
		Attributes:        row.Attributes,
	}
	if res.Attributes != nil {
		set.Attributes = res.Attributes
	}
	var err error
	if set.ExternalRefCiphertext, err = s.seal(row, "external-ref", []byte(res.ExternalRef)); err != nil {
		return storage.ManagedResourceSettlement{}, err
	}
	if set.CredentialsCiphertext, err = s.seal(row, "credentials", res.Credentials); err != nil {
		return storage.ManagedResourceSettlement{}, err
	}
	if res.WebhookConfigured && webhookSecret != "" {
		if set.WebhookSecretCiphertext, err = s.seal(row, "webhook-secret", []byte(webhookSecret)); err != nil {
			return storage.ManagedResourceSettlement{}, err
		}
	}
	return set, nil
}

// driveRepair continues a claimed provisioning row: a row that never got a
// provider identity retries Provision from scratch; one that did is repaired in
// place.
func (s *Service) driveRepair(ctx context.Context, row storage.ManagedResource) (storage.ManagedResource, error) {
	if len(row.ExternalRefCiphertext) == 0 {
		return s.driveProvision(ctx, row)
	}
	reg, err := s.registry.lookup(row.ResourceType)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	h, err := s.handle(row)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	res, err := reg.provisioner.Repair(ctx, h)
	// Capture the pending signal before the seal calls below reuse err.
	pending := errors.Is(err, ErrPending)
	pendingReason := ""
	if pending {
		pendingReason = err.Error()
	}
	if err != nil && !pending {
		settled, settleErr := s.settleFailure(ctx, row, storage.ResourceFailed, err)
		if settleErr != nil {
			return storage.ManagedResource{}, settleErr
		}
		return settled, fmt.Errorf("provisioning: repair %s: %w", row.ID, err)
	}
	// Repair carries the row's existing sealed identity forward, re-sealing only
	// the fields the provider actually refreshed — a pending poll usually returns
	// only updated attributes (a domain_status, a connection_status).
	set := storage.ManagedResourceSettlement{
		ExternalRefCiphertext:   row.ExternalRefCiphertext,
		CredentialsCiphertext:   row.CredentialsCiphertext,
		WebhookSecretCiphertext: row.WebhookSecretCiphertext,
		WebhookConfigured:       row.WebhookConfigured || res.WebhookConfigured,
		Attributes:              row.Attributes,
	}
	if res.Attributes != nil {
		set.Attributes = res.Attributes
	}
	if res.ExternalRef != "" {
		if set.ExternalRefCiphertext, err = s.seal(row, "external-ref", []byte(res.ExternalRef)); err != nil {
			return storage.ManagedResource{}, err
		}
	}
	if res.Credentials != nil {
		if set.CredentialsCiphertext, err = s.seal(row, "credentials", res.Credentials); err != nil {
			return storage.ManagedResource{}, err
		}
	}
	if pending {
		set.Status = storage.ResourceProvisioning
		set.LastError = pendingReason
		return s.store.SettleManagedResource(ctx, row.ID, row.OrgID, row.Mode, set)
	}
	set.Status = storage.ResourceActive
	settled, err := s.store.SettleManagedResource(ctx, row.ID, row.OrgID, row.Mode, set)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	s.recordCost(ctx, settled, "repair", res.Cost)
	s.notifyActive(ctx, settled)
	return settled, nil
}

// driveRelease runs the provider Release call for a claimed row. Success drops
// every stored secret; failure keeps the row in releasing with the error, so
// the reconciler retries until the provider lets go.
func (s *Service) driveRelease(ctx context.Context, row storage.ManagedResource) (storage.ManagedResource, error) {
	reg, err := s.registry.lookup(row.ResourceType)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	h, err := s.handle(row)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	if h.ExternalRef != "" {
		if err := reg.provisioner.Release(ctx, h); err != nil {
			settled, settleErr := s.settleFailure(ctx, row, storage.ResourceReleasing, err)
			if settleErr != nil {
				return storage.ManagedResource{}, settleErr
			}
			return settled, fmt.Errorf("provisioning: release %s: %w", row.ID, err)
		}
	}
	return s.store.SettleManagedResource(ctx, row.ID, row.OrgID, row.Mode, storage.ManagedResourceSettlement{
		Status:     storage.ResourceReleased,
		Attributes: row.Attributes,
	})
}

// handle decrypts a row's provider identity and credentials for one call.
func (s *Service) handle(row storage.ManagedResource) (Handle, error) {
	h := Handle{
		OrgID: row.OrgID, Mode: row.Mode,
		ResourceID: row.ID, ResourceType: row.ResourceType,
		Attributes: row.Attributes,
	}
	if len(row.ExternalRefCiphertext) > 0 {
		ref, err := s.cipher.OpenFor(s.purpose(row, "external-ref"), row.ExternalRefCiphertext)
		if err != nil {
			return Handle{}, fmt.Errorf("provisioning: open external ref for %s: %w", row.ID, err)
		}
		h.ExternalRef = string(ref)
	}
	if len(row.CredentialsCiphertext) > 0 {
		creds, err := s.cipher.OpenFor(s.purpose(row, "credentials"), row.CredentialsCiphertext)
		if err != nil {
			return Handle{}, fmt.Errorf("provisioning: open credentials for %s: %w", row.ID, err)
		}
		h.Credentials = creds
	}
	return h, nil
}

// seal encrypts one field bound to this row's scope. Empty plaintext seals to
// nothing: the column stays NULL rather than holding a pointless ciphertext.
func (s *Service) seal(row storage.ManagedResource, field string, plaintext []byte) ([]byte, error) {
	if len(plaintext) == 0 {
		return nil, nil
	}
	blob, err := s.cipher.SealFor(s.purpose(row, field), plaintext)
	if err != nil {
		return nil, fmt.Errorf("provisioning: seal %s for %s: %w", field, row.ID, err)
	}
	return blob, nil
}

func (s *Service) purpose(row storage.ManagedResource, field string) string {
	return secrets.ManagedResourcePurpose(row.OrgID, row.Mode, row.ID, field)
}

// settleKeeping settles a row into status, carrying its stored secrets and
// attributes forward unchanged.
func (s *Service) settleKeeping(ctx context.Context, row storage.ManagedResource, status, lastError string) (storage.ManagedResource, error) {
	return s.store.SettleManagedResource(ctx, row.ID, row.OrgID, row.Mode, storage.ManagedResourceSettlement{
		Status:                  status,
		ExternalRefCiphertext:   row.ExternalRefCiphertext,
		CredentialsCiphertext:   row.CredentialsCiphertext,
		WebhookSecretCiphertext: row.WebhookSecretCiphertext,
		WebhookConfigured:       row.WebhookConfigured,
		Attributes:              row.Attributes,
		LastError:               lastError,
	})
}

func (s *Service) settleFailure(ctx context.Context, row storage.ManagedResource, status string, cause error) (storage.ManagedResource, error) {
	return s.settleKeeping(ctx, row, status, cause.Error())
}

// recordCost stores what the provider charged, keyed for idempotent replay. A
// cost that fails to record is logged, not fatal: the operation itself
// succeeded, and the append-only cost ledger is reconciled against provider
// invoices later.
func (s *Service) recordCost(ctx context.Context, row storage.ManagedResource, kind string, c *Cost) {
	if c == nil {
		return
	}
	opID := c.OperationID
	if opID == "" {
		opID = kind + ":" + row.ID
	}
	err := s.store.RecordProviderCost(ctx, storage.ProviderCost{
		OperationID: opID, OrgID: row.OrgID, Mode: row.Mode, ResourceID: row.ID,
		Provider: row.Provider, Kind: kind, AmountMicros: c.AmountMicros,
		Currency: c.Currency, OccurredAt: s.clock.Now(),
	})
	if err != nil {
		s.log.Error("provisioning: record provider cost", "resource", row.ID, "op", opID, "err", err)
	}
}

// mintWebhookSecret returns a fresh random secret for a provider webhook.
func mintWebhookSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("provisioning: mint webhook secret: %w", err)
	}
	return "whsec_" + hex.EncodeToString(buf), nil
}
