// Package mailboxbind is the composition seam for the Composio-backed mailbox
// provider. It is the only shadwayd package that imports providers/mailbox, so
// the Composio client stays confined here while the rest of the service works
// against the provisioning, channel, and storage ports.
//
// It assembles the provider over the app's send store, exposes its channel
// Descriptor for binding, and drives email_inbox provisioning: begin an OAuth
// connection, poll it to active, enable the inbound trigger, and disconnect on
// release. The send store gives mailbox.send and mailbox.reply their idempotency
// and writes the thread correlation that wakes a task on an inbound reply.
package mailboxbind

import (
	"context"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox"
	"github.com/shadwayhq/shadway-runtime/source"
	"github.com/shadwayhq/shadway-runtime/source/gmail"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// CredentialResolver opens a source instance's task-bound credential ref into
// the connection identity the Gmail source reads under. It is the same boundary
// the mailbox capability resolves its send credential through, so the source
// and the capability run against one connection under one vault handle.
// execution.Resolver satisfies it.
type CredentialResolver interface {
	Resolve(ctx context.Context, credentialRef string) (shadway.Credentials, error)
}

// ResourceType and ProviderName name the managed resource and its internal
// provider, matching the entitlements catalog's ExecutionResourceType for the
// mailbox add-on.
const (
	ResourceType = "email_inbox"
	ProviderName = "mailbox"
)

// Config is the deployment material the mailbox binding needs, set once at
// startup — never per task.
type Config struct {
	APIKey        string
	WebhookSecret string
	AuthConfigIDs map[string]string
}

// Deps are the binding's collaborators.
type Deps struct {
	Store  *storage.Store
	Clock  shadway.Clock
	Config Config
	// OnConnected runs once a mailbox's connection turns active, with the
	// person who connected it. It is optional and must not fail the
	// connection: it is where Shadway picks up their photo.
	OnConnected func(ctx context.Context, c Connected)
	// Files opens the files a send attaches. Nil refuses sends with files.
	Files mailbox.FileSource
}

// Connected is a mailbox that just finished connecting.
type Connected struct {
	OrgID        string
	ConnectedBy  string
	Toolkit      string
	ConnectionID string
}

// Binding is the assembled mailbox provider plus its provisioner. apiKey is
// retained so the Gmail evidence source can be built per retrieval against the
// same Composio deployment key the capability sends under.
type Binding struct {
	provider    *mailbox.Provider
	provisioner *Provisioner
	apiKey      string
}

// New assembles the mailbox binding.
func New(d Deps) (*Binding, error) {
	if d.Store == nil {
		return nil, fmt.Errorf("mailboxbind: store is required")
	}
	p, err := mailbox.New(mailbox.Config{
		APIKey:        d.Config.APIKey,
		WebhookSecret: d.Config.WebhookSecret,
		AuthConfigIDs: d.Config.AuthConfigIDs,
		Store:         &sendStore{store: d.Store},
		Clock:         d.Clock,
		Files:         d.Files,
	})
	if err != nil {
		return nil, fmt.Errorf("mailboxbind: build provider: %w", err)
	}
	return &Binding{provider: p, provisioner: &Provisioner{provider: p, onConnected: d.OnConnected}, apiKey: d.Config.APIKey}, nil
}

// SourceFactory binds the Gmail source kind to the connection a task grants. The
// factory resolves the grant's credential ref just in time — never before the
// retrieval gateway has allowed the request — unpacks the connection identity,
// and reads the mailbox as that delegated principal. A missing or malformed ref
// is a wiring error, surfaced so the retrieval records a failure rather than
// silently reading the wrong mailbox.
func (b *Binding) SourceFactory(resolver CredentialResolver) sourcebind.Factory {
	return func(ctx context.Context, _ source.Instance, credentialRef string, _ artifact.Scope) (source.EvidenceSource, error) {
		creds, err := resolver.Resolve(ctx, credentialRef)
		if err != nil {
			return nil, fmt.Errorf("mailboxbind: resolve gmail credential: %w", err)
		}
		acct, err := mailbox.ParseRef(creds.Ref)
		if err != nil {
			return nil, fmt.Errorf("mailboxbind: %w", err)
		}
		return gmail.New(gmail.Config{
			APIKey:             b.apiKey,
			UserID:             acct.UserID,
			ConnectedAccountID: acct.ConnectionID,
		})
	}
}

// Descriptor is the provider's channel contract, for provider.Bind.
func (b *Binding) Descriptor() provider.Descriptor { return b.provider.Descriptor() }

// Provisioner drives email_inbox resources.
func (b *Binding) Provisioner() *Provisioner { return b.provisioner }

// Vocabulary is the mailbox action vocabulary the catalog activates from.
func Vocabulary() shadway.Vocabulary { return mailbox.Actions }

// ManagedActions is the set of mailbox actions whose execution is enabled in the
// catalog. All three ship: read a conversation, start one, and reply within one.
func ManagedActions() []string {
	return []string{"mailbox.read_thread", "mailbox.send", "mailbox.reply"}
}
