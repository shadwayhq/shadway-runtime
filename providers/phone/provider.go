package phone

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// Config assembles one Provider at the composition root. APIKey, the voice-agent
// pin, and the webhook secret are the deployment's project-level material —
// construction-time only, never per-task, never in a Result or an event.
type Config struct {
	// APIKey is the deployment's Retell key. Retell also signs its webhooks with
	// this key, so it doubles as the default webhook-verification secret.
	APIKey string
	// BaseURL overrides the Retell endpoint (tests; staged migrations). Empty
	// selects the production endpoint.
	BaseURL string
	// VoiceAgentID is the deployment's voice agent bound to every call (v1). It
	// must carry no ungoverned consequential tools — speak, listen, hang up, DTMF
	// only; consequential effects are Shadway-governed actions, not agent tools.
	VoiceAgentID string
	// VoiceAgentVersion pins the published voice-agent version, so republishing
	// the shared agent cannot change realtime behavior under already-created
	// mandates. Zero leaves the version unpinned (not recommended in production).
	VoiceAgentVersion int
	// SIPHeaders are custom SIP headers attached to every outbound call —
	// whatever the trunk's auth scheme demands beyond the credentials on the
	// imported number. The composition root supplies them, so the vendor-specific
	// header names stay out of this module.
	SIPHeaders map[string]string
	// WebhookSecret verifies inbound Retell deliveries. Empty falls back to
	// APIKey (Retell's own signing key). A separate value is a dev/env override.
	WebhookSecret string
	// WebhookSecrets yields the current signing secret at verification time — for
	// deployments that rotate the verification key out of band. When set it is
	// read (and briefly cached) instead of the static secret.
	WebhookSecrets SecretSource
	// Store is the app-backed call-record persistence (see [CallStore]).
	Store CallStore
	// Clock is the deployment clock (never wall-clock reads).
	Clock shadway.Clock
}

// SecretSource yields the current inbound webhook signing secret. Resolution
// happens at verification time, not construction, for deployments that rotate
// the key out of band.
type SecretSource interface {
	WebhookSecret(ctx context.Context) (string, error)
}

// SecretSourceFunc adapts a function to [SecretSource].
type SecretSourceFunc func(ctx context.Context) (string, error)

// WebhookSecret implements [SecretSource].
func (f SecretSourceFunc) WebhookSecret(ctx context.Context) (string, error) { return f(ctx) }

// Provider is the phone capability, assembled: the execute half, the
// reconciler, the optional ingress half, and the number/agent lifecycle helpers
// the shadwayd bind package drives. Construct with [New]; consume with
// provider.Bind(registry, p.Descriptor()).
type Provider struct {
	client            *retell.Client
	store             CallStore
	clock             shadway.Clock
	translator        *translator
	voiceAgentID      string
	voiceAgentVersion int
	sipHeaders        map[string]string
	voices            voiceCache
}

// New validates cfg and assembles the provider.
func New(cfg Config) (*Provider, error) {
	if cfg.Store == nil {
		return nil, errors.New("phone: Config.Store is required")
	}
	if cfg.Clock == nil {
		return nil, errors.New("phone: Config.Clock is required")
	}
	client, err := retell.NewClient(retell.Config{APIKey: cfg.APIKey, BaseURL: cfg.BaseURL})
	if err != nil {
		return nil, err
	}
	p := &Provider{
		client:            client,
		store:             cfg.Store,
		clock:             cfg.Clock,
		voiceAgentID:      cfg.VoiceAgentID,
		voiceAgentVersion: cfg.VoiceAgentVersion,
		sipHeaders:        maps.Clone(cfg.SIPHeaders),
	}
	// Retell signs deliveries with the account API key; the static secret defaults
	// to it, so a deployment with an API key gets a working ingress half for free.
	secret := cfg.WebhookSecret
	if secret == "" {
		secret = cfg.APIKey
	}
	if secret != "" || cfg.WebhookSecrets != nil {
		p.translator = &translator{secret: secret, source: cfg.WebhookSecrets}
	}
	return p, nil
}

// SetCallObserver registers the app's call record, which receives the detail of
// every verified call-event webhook (transcript, recording, analysis) before
// the event routes. Call it once at wiring, before ingress serves. A provider
// without an ingress half has nothing to observe and ignores it.
func (p *Provider) SetCallObserver(o CallObserver) {
	if p.translator != nil {
		p.translator.observer = o
	}
}

// Descriptor returns the provider's full contract for provider.Bind. Every call
// is verified (read-after-write): a placement whose outcome was ambiguous is
// reconciled rather than blindly re-dialed, since Retell offers no idempotency
// key.
func (p *Provider) Descriptor() provider.Descriptor {
	d := provider.Descriptor{
		Name:       providerName,
		Capability: "phone",
		Actions:    Actions,
		Channel: &channel{
			client: p.client, store: p.store, clock: p.clock,
			voiceAgentID: p.voiceAgentID, voiceAgentVersion: p.voiceAgentVersion,
			sipHeaders: p.sipHeaders,
		},
		Reconciler:   &reconciler{client: p.client, store: p.store},
		Verification: shadway.VerifyReadAfterWrite,
	}
	if p.translator != nil {
		d.Translator = p.translator
		// Cloned so no Descriptor consumer can rewrite the package-level contract.
		d.Events = slices.Clone(Events)
	}
	return d
}
