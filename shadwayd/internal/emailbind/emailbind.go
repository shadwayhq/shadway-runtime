// Package emailbind is the composition seam for the Resend-backed email
// provider. It is the only shadwayd package that imports providers/email, so the
// provider's hand-rolled Resend client stays confined here while the rest of the
// service works against the provisioning, channel, and storage ports.
//
// It assembles the provider over an app-backed send store, exposes the
// provider's channel Descriptor for binding, drives email_sender provisioning,
// and owns the platform webhook-endpoint singleton.
package emailbind

import (
	"context"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/email"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// account names the provider account the platform operates. BYO provider keys
// would add accounts keyed by their own identity; the beta has one.
const account = "platform"

// Config is the deployment material the email binding needs. It is
// project-level, set once at startup — never per task.
type Config struct {
	APIKey         string
	PlatformDomain string
	// WebhookSecret is a dev-only override used to verify inbound Resend
	// deliveries before an endpoint has been provisioned. Production verifies
	// with the secret Resend minted, sealed on the endpoint row.
	WebhookSecret string
	// PublicBaseURL is this deployment's externally reachable base URL; the
	// webhook singleton points Resend's endpoint at PublicBaseURL + /ingress/email.
	// Empty leaves the provider execute-only with no ingress.
	PublicBaseURL string
}

// Deps are the binding's collaborators.
type Deps struct {
	Store  *storage.Store
	Cipher *secrets.Cipher
	Clock  shadway.Clock
	Config Config
	// Files opens the files a send attaches. Nil refuses sends with files.
	Files email.FileSource
}

// Binding is the assembled email provider plus its provisioner and webhook
// singleton.
type Binding struct {
	provider    *email.Provider
	provisioner *Provisioner
	store       *storage.Store
	cipher      *secrets.Cipher
	webhookBase string
}

// New assembles the email binding. It fails if the provider cannot be built (a
// missing store or clock is a wiring bug, not a runtime condition).
func New(d Deps) (*Binding, error) {
	if d.Store == nil || d.Cipher == nil {
		return nil, fmt.Errorf("emailbind: Store and Cipher are required")
	}
	store := &sendStore{store: d.Store, cipher: d.Cipher}
	p, err := email.New(email.Config{
		APIKey:         d.Config.APIKey,
		PlatformDomain: d.Config.PlatformDomain,
		WebhookSecret:  d.Config.WebhookSecret,
		// Production verifies inbound deliveries with the Resend-minted secret
		// sealed on the endpoint row, resolved just in time (it is minted after the
		// provider is built). The static WebhookSecret above, when set, overrides it.
		WebhookSecrets: email.SecretSourceFunc(func(ctx context.Context) (string, error) {
			return readSealedWebhookSecret(ctx, d.Store, d.Cipher)
		}),
		Store: store,
		Clock: d.Clock,
		Files: d.Files,
	})
	if err != nil {
		return nil, fmt.Errorf("emailbind: build provider: %w", err)
	}
	return &Binding{
		provider:    p,
		provisioner: &Provisioner{provider: p, store: d.Store},
		store:       d.Store,
		cipher:      d.Cipher,
		webhookBase: d.Config.PublicBaseURL,
	}, nil
}

// Descriptor is the provider's channel contract, for provider.Bind.
func (b *Binding) Descriptor() provider.Descriptor { return b.provider.Descriptor() }

// Provisioner drives email_sender resources.
func (b *Binding) Provisioner() *Provisioner { return b.provisioner }

// Vocabulary is the email action vocabulary the catalog activates from.
func Vocabulary() shadway.Vocabulary { return email.Actions }

// ManagedActions is the subset of email actions whose execution is enabled this
// milestone; the rest are cataloged but stay unavailable.
func ManagedActions() []string { return []string{"email.send", "email.get_delivery"} }

// ReadReceived reads an email Resend received at a Shadway or custom-domain
// address, by the id its event carried.
func (b *Binding) ReadReceived(ctx context.Context, id string) (email.Received, error) {
	return b.provider.ReadReceived(ctx, id)
}
