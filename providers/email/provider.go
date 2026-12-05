package email

import (
	"context"
	"errors"
	"slices"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
)

// Config assembles one Provider at the composition root. APIKey, PlatformDomain,
// and WebhookSecret are the deployment's project-level material —
// construction-time only, never per-task, never in a Result or an event.
type Config struct {
	// APIKey is the deployment's platform Resend key: the default sending key
	// when a task brings no key of its own. Empty runs the provider purely on
	// per-task BYO keys (each execution must then carry one).
	APIKey string
	// BaseURL overrides the Resend endpoint (tests; staged migrations). Empty
	// selects the production endpoint.
	BaseURL string
	// PlatformDomain is the shared domain platform senders send from
	// ("mail.shadway.com"). Required to provision platform senders; unused for
	// custom-domain senders.
	PlatformDomain string
	// WebhookSecret verifies inbound Resend deliveries with a static secret — a
	// dev/env override. When set it wins over WebhookSecrets. Empty falls back to
	// WebhookSecrets, and with neither the Descriptor carries no Translator and the
	// provider is execute-only.
	WebhookSecret string
	// WebhookSecrets yields the current signing secret at verification time —
	// production's path, over the provider-minted secret sealed at the endpoint.
	// The translator caches its value briefly so a delivery burst does not read
	// the source on every event.
	WebhookSecrets SecretSource
	// Store is the app-backed send-record persistence (see [SendStore]).
	Store SendStore
	// Clock is the deployment clock (idempotency-window math; never wall-clock
	// reads).
	Clock shadway.Clock
	// Files opens the files a send attaches, named by the ids the job's own
	// reads returned. Without one, a send that attaches files is refused.
	Files FileSource
}

// File is one file a send attaches.
type File struct {
	Name      string
	MediaType string
	Content   []byte
}

// FileSource opens a file a send attaches. key is the send's idempotency
// key, which names the task whose files may be attached. Files are
// immutable, so a replay under the same key attaches the same bytes.
type FileSource interface {
	Open(ctx context.Context, key, ref string) (File, error)
}

// SecretSource yields the current inbound webhook signing secret. The ingress
// edge implements it over the sealed, Resend-minted endpoint secret. Resolution
// happens at verification time, not construction, because the secret is minted
// after the provider is built (when its webhook endpoint is first provisioned).
type SecretSource interface {
	WebhookSecret(ctx context.Context) (string, error)
}

// SecretSourceFunc adapts a function to [SecretSource].
type SecretSourceFunc func(ctx context.Context) (string, error)

// WebhookSecret implements [SecretSource].
func (f SecretSourceFunc) WebhookSecret(ctx context.Context) (string, error) { return f(ctx) }

// Provider is the email capability, assembled: the execute half, the
// reconciler, and the optional ingress half, plus the sender/webhook lifecycle
// helpers the shadwayd bind package drives. Construct with [New]; consume with
// provider.Bind(registry, p.Descriptor()).
type Provider struct {
	client         *resend.Client
	store          SendStore
	clock          shadway.Clock
	translator     *translator
	platformDomain string
	files          FileSource
}

// New validates cfg and assembles the provider.
func New(cfg Config) (*Provider, error) {
	if cfg.Store == nil {
		return nil, errors.New("email: Config.Store is required")
	}
	if cfg.Clock == nil {
		return nil, errors.New("email: Config.Clock is required")
	}
	client, err := resend.NewClient(resend.Config{
		APIKey:  cfg.APIKey,
		BaseURL: cfg.BaseURL,
	})
	if err != nil {
		return nil, err
	}
	p := &Provider{
		client:         client,
		store:          cfg.Store,
		files:          cfg.Files,
		clock:          cfg.Clock,
		platformDomain: cfg.PlatformDomain,
	}
	if cfg.WebhookSecret != "" || cfg.WebhookSecrets != nil {
		p.translator = &translator{secret: cfg.WebhookSecret, source: cfg.WebhookSecrets, client: p.client}
	}
	return p, nil
}

// Descriptor returns the provider's full contract for provider.Bind. The
// binding verifies every send (read-after-write): email is the highest-
// consequence capability in the managed set, and reconciliation doubles as
// RFC-ID enrichment.
func (p *Provider) Descriptor() provider.Descriptor {
	d := provider.Descriptor{
		Name:         providerName,
		Capability:   "email",
		Actions:      Actions,
		Channel:      &channel{client: p.client, store: p.store, clock: p.clock, files: p.files},
		Reconciler:   &reconciler{client: p.client, store: p.store, clock: p.clock},
		Verification: shadway.VerifyReadAfterWrite,
	}
	if p.translator != nil {
		d.Translator = p.translator
		// Cloned so no Descriptor consumer can rewrite the package-level contract.
		d.Events = slices.Clone(Events)
	}
	return d
}
