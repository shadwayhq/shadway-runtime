package mailbox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
)

// Config assembles one Provider at the composition root. APIKey and
// WebhookSecret are the backend's project-level material — construction-time
// only, never per-task, never in a Result or an event.
type Config struct {
	// APIKey authenticates this deployment to the execution backend.
	APIKey string
	// BaseURL overrides the backend endpoint (tests; staged migrations).
	// Empty selects the production endpoint.
	BaseURL string
	// WebhookSecret verifies inbound trigger deliveries. Empty disables the
	// ingress half: the Descriptor then carries no Translator, and the
	// provider is execute-only.
	WebhookSecret string
	// AuthConfigIDs names the backend auth configuration (ac_…) accounts are
	// connected under, per toolkit. The backend requires one on every connect
	// and has no implicit default: an auth config is what selects the OAuth
	// app, managed or custom. A toolkit without an entry cannot be connected.
	AuthConfigIDs map[string]string
	// Store is the app-backed send-record persistence (see [SendStore]).
	Store SendStore
	// Clock is the deployment clock (probe windows; never wall-clock reads).
	Clock shadway.Clock
	// ToolkitVersions optionally overrides the pinned per-toolkit tool
	// schema revisions.
	ToolkitVersions map[string]string

	// Files resolves the files a send attaches, named by the ids the job's
	// own reads returned. Without one, a send that attaches files is
	// refused.
	Files FileSource
}

// FileSource opens a file a send attaches. key is the send's idempotency
// key, which names the task whose files may be attached.
type FileSource interface {
	Open(ctx context.Context, key, ref string) (OutgoingFile, error)
}

// Provider is the mailbox capability, assembled: both halves plus the account
// lifecycle. Construct with [New]; consume with
// provider.Bind(registry, p.Descriptor()).
type Provider struct {
	client        *composio.Client
	mailers       map[string]mailer
	store         SendStore
	clock         shadway.Clock
	files         FileSource
	translator    *translator
	authConfigIDs map[string]string
}

// New validates cfg and assembles the provider.
func New(cfg Config) (*Provider, error) {
	if cfg.Store == nil {
		return nil, errors.New("mailbox: Config.Store is required")
	}
	if cfg.Clock == nil {
		return nil, errors.New("mailbox: Config.Clock is required")
	}
	client, err := composio.NewClient(composio.Config{
		APIKey:          cfg.APIKey,
		BaseURL:         cfg.BaseURL,
		ToolkitVersions: cfg.ToolkitVersions,
	})
	if err != nil {
		return nil, err
	}
	mailers := make(map[string]mailer, 2)
	for toolkit, m := range composio.Mailers(client) {
		mailers[toolkit] = m
	}
	p := &Provider{
		client:  client,
		mailers: mailers,
		store:   cfg.Store,
		clock:   cfg.Clock,
		files:   cfg.Files,
		// Cloned so the caller's map can't reroute connect flows after assembly.
		authConfigIDs: maps.Clone(cfg.AuthConfigIDs),
	}
	if cfg.WebhookSecret != "" {
		p.translator = &translator{secret: cfg.WebhookSecret, mailers: mailers}
	}
	return p, nil
}

// Events declares the inbound contract the ingress half emits — the data the
// conformance harness holds the translator to, and the control plane's
// webhook-event schema source.
var Events = []provider.EventSpec{{
	Kind:        KindReceived,
	Description: "A new message arrived on a connected mailbox's watched conversation.",
	// Typed correlation-key namespaces the event carries. "account" scopes the
	// lookup to one tenant's mailbox; "thread"/"message" are the toolkit's own
	// ids; "rfc822" is the RFC 5322 In-Reply-To/References bridge to a message
	// sent through another provider.
	CorrelationKeys: []string{"account", "thread", "message", "rfc822"},
	Payload: []shadway.ParamSpec{
		{Key: "thread_id", Type: shadway.ParamString, Required: true, Description: "Conversation id ('' when the mailbox yielded none)."},
		{Key: "message_id", Type: shadway.ParamString, Required: true, Description: "The received message's id."},
		{Key: "rfc_message_id", Type: shadway.ParamString, Description: "The message's RFC 5322 Message-ID (brackets stripped); '' when the toolkit omits it."},
		{Key: "from", Type: shadway.ParamString, Required: true, Description: "Sender address."},
		{Key: "to", Type: shadway.ParamStringList, Required: true, Description: "Recipient addresses."},
		{Key: "subject", Type: shadway.ParamString, Required: true, Description: "Subject line."},
		{Key: "body_text", Type: shadway.ParamString, Required: true, MaxLen: payloadBodyLimit, Description: "Body text, clipped to 1KB (read the thread for the rest)."},
		{Key: "sent_at", Type: shadway.ParamString, Required: true, Description: "RFC 3339 send time."},
	},
}}

// Descriptor returns the provider's full contract for provider.Bind. The
// binding verifies every send (read-after-write): email is the demo's
// highest-consequence capability, and its sends are cheap to check.
func (p *Provider) Descriptor() provider.Descriptor {
	d := provider.Descriptor{
		Name:         providerName,
		Capability:   "mailbox",
		Actions:      Actions,
		Channel:      &channel{mailers: p.mailers, store: p.store, clock: p.clock, files: p.files},
		Reconciler:   &reconciler{mailers: p.mailers, store: p.store, clock: p.clock},
		Verification: shadway.VerifyReadAfterWrite,
	}
	if p.translator != nil {
		d.Translator = p.translator
		// Cloned so no Descriptor consumer can rewrite the package-level contract.
		d.Events = slices.Clone(Events)
	}
	return d
}

// BeginConnect starts the hosted account-connection flow for one end user
// and toolkit: redirect the user to AuthURL; once they finish, the
// connection identified by ConnectionID is live and [PackRef] of the
// resulting Account becomes the task grant's credential ref. The app then
// calls [Provider.EnableInbound] to start receiving that mailbox's events.
func (p *Provider) BeginConnect(ctx context.Context, userID, toolkit string) (ConnectSession, error) {
	return p.BeginConnectReturning(ctx, userID, toolkit, "")
}

// BeginConnectReturning is [Provider.BeginConnect] with a callbackURL the
// hosted consent page returns the user to once they finish. The caller owns
// validating it: the provider forwards it verbatim. Empty behaves exactly
// like BeginConnect.
func (p *Provider) BeginConnectReturning(ctx context.Context, userID, toolkit, callbackURL string) (ConnectSession, error) {
	if _, ok := p.mailers[toolkit]; !ok {
		return ConnectSession{}, fmt.Errorf("mailbox: unknown toolkit %q", toolkit)
	}
	authConfigID := p.authConfigIDs[toolkit]
	if authConfigID == "" {
		return ConnectSession{}, fmt.Errorf("mailbox: no auth config configured for toolkit %q", toolkit)
	}
	resp, err := p.client.LinkAccount(ctx, composio.LinkRequest{UserID: userID, AuthConfigID: authConfigID, CallbackURL: callbackURL})
	if err != nil {
		return ConnectSession{}, err
	}
	if resp.RedirectURL == "" || resp.ConnectedAccountID == "" {
		// A link without a URL or an account cannot be completed or repaired;
		// refusing here keeps a half-formed resource from being parked pending.
		return ConnectSession{}, errors.New("mailbox: backend returned an incomplete link session")
	}
	return ConnectSession{
		AuthURL:      resp.RedirectURL,
		LinkToken:    resp.LinkToken,
		ConnectionID: resp.ConnectedAccountID,
	}, nil
}

// EnableInbound subscribes the connected account's new-message trigger so
// replies wake tasks. Upsert semantics: safe to call again (re-connects,
// config changes).
func (p *Provider) EnableInbound(ctx context.Context, acct Account) error {
	slug, config, ok := composio.NewMessageTrigger(acct.Toolkit)
	if !ok {
		return fmt.Errorf("mailbox: toolkit %q has no inbound trigger", acct.Toolkit)
	}
	if acct.UserID == "" {
		// Projects with 2FA refuse an upsert with no owner, and a trigger keyed
		// on nobody could not be revoked per user later.
		return errors.New("mailbox: account has no user id; cannot enable inbound")
	}
	_, err := p.client.UpsertTrigger(ctx, slug, composio.TriggerUpsertRequest{
		ConnectedAccountID: acct.ConnectionID,
		UserID:             acct.UserID,
		TriggerConfig:      config,
	})
	return err
}

// CheckConnection reads a connected account's current health and reconstructs
// its [Account]. The managed-resource provisioner polls this to drive a
// pending connection to active (and to notice a later revocation); the
// returned status is normalized across toolkits so callers never branch on a
// vendor string.
func (p *Provider) CheckConnection(ctx context.Context, connectionID string) (Account, ConnectionStatus, error) {
	ca, err := p.client.GetConnection(ctx, connectionID)
	if err != nil {
		return Account{}, ConnectionUnknown, err
	}
	acct := Account{
		Toolkit:      normalizeToolkit(ca.Toolkit),
		UserID:       ca.UserID,
		ConnectionID: ca.ID,
	}
	if acct.ConnectionID == "" {
		// The backend echoed no id; the one we asked about is still the identity.
		acct.ConnectionID = connectionID
	}
	return acct, connectionStatusOf(ca.Status), nil
}

// AccountAddress reads a connected mailbox's own email address from the
// toolkit's profile tool. The connected-account API does not expose it, and
// the address is what replies are directed to, so it must come from the
// mailbox itself rather than from anything the connecting user typed. An
// empty address with a nil error means the profile did not include one.
func (p *Provider) AccountAddress(ctx context.Context, acct Account) (string, error) {
	return p.client.ProfileAddress(ctx, acct.Toolkit, acct.UserID, acct.ConnectionID)
}

// Disconnect revokes a connected account. It is idempotent: a connection
// already gone reports success, so releasing a resource never wedges on a
// second call.
func (p *Provider) Disconnect(ctx context.Context, connectionID string) error {
	return p.client.DeleteConnection(ctx, connectionID)
}

// ConnectSession is one begun account connection: where to send the user,
// and the connection their consent will activate.
type ConnectSession struct {
	AuthURL      string
	LinkToken    string
	ConnectionID string
}

// ConnectionStatus is a connected mailbox's normalized health. The zero value
// is [ConnectionUnknown]: a state the backend reported that this provider
// version does not recognize, treated as not-yet-usable.
type ConnectionStatus int

const (
	// ConnectionUnknown is an unrecognized or unread backend state.
	ConnectionUnknown ConnectionStatus = iota
	// ConnectionPending is consent begun but not yet completed.
	ConnectionPending
	// ConnectionActive is a usable connection.
	ConnectionActive
	// ConnectionFailed is consent that failed or was revoked.
	ConnectionFailed
	// ConnectionExpired needs reauthorization.
	ConnectionExpired
)

// String renders the status for resource attributes and logs.
func (s ConnectionStatus) String() string {
	switch s {
	case ConnectionPending:
		return "pending"
	case ConnectionActive:
		return "active"
	case ConnectionFailed:
		return "failed"
	case ConnectionExpired:
		return "expired"
	default:
		return "unknown"
	}
}

// connectionStatusOf maps the backend's account state onto the normalized set.
// Spellings vary across backend revisions, so match case-insensitively and
// default unknown states to not-usable rather than guessing usable.
func connectionStatusOf(backend string) ConnectionStatus {
	switch strings.ToUpper(strings.TrimSpace(backend)) {
	case "ACTIVE":
		return ConnectionActive
	case "INITIATED", "INITIALIZING", "INITIALIZED", "PENDING":
		return ConnectionPending
	case "EXPIRED":
		return ConnectionExpired
	case "FAILED", "INACTIVE", "REVOKED", "DELETED":
		return ConnectionFailed
	default:
		return ConnectionUnknown
	}
}

// normalizeToolkit lower-cases the backend's toolkit label so it matches the
// provider's toolkit constants; an unrecognized value passes through for the
// caller to reject.
func normalizeToolkit(backend string) string {
	return strings.ToLower(strings.TrimSpace(backend))
}
