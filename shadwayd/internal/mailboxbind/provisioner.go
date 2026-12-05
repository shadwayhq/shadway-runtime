package mailboxbind

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
)

// provisionAttrs is the operator-supplied request for an email_inbox: which
// toolkit (gmail, outlook) and which end user to connect. Both are required —
// BeginConnect cannot start without them, which is why granting the mailbox
// add-on does not auto-provision.
type provisionAttrs struct {
	Toolkit string `json:"toolkit"`
	User    string `json:"user"`
	// ConnectedBy is the person who connected the mailbox. A mailbox is a
	// workspace resource, but reading it to suggest work is personal: only
	// its owner's discovery may read it.
	ConnectedBy string `json:"connected_by,omitempty"`
	// CallbackURL is where the consent page returns the user. The API
	// validates it against the deployment allowlist before it gets here.
	CallbackURL string `json:"callback_url,omitempty"`
}

// storedAttrs is the non-secret attribute set an email_inbox carries. The
// connection id and connected address are trusted metadata the ingress edge and
// reply-to injection read; they appear only once the connection is active. The
// OAuth connect URL is never here — it is sealed in credentials during the
// pending phase.
type storedAttrs struct {
	Toolkit          string `json:"toolkit"`
	User             string `json:"user,omitempty"`
	ConnectionStatus string `json:"connection_status"`
	ConnectionID     string `json:"connection_id,omitempty"`
	Address          string `json:"address,omitempty"`
	ConnectedBy      string `json:"connected_by,omitempty"`
}

// pendingCredentials seals the one-time OAuth connect link while a connection is
// pending. The operator unseals it once through `resources connect-url`.
type pendingCredentials struct {
	ConnectURL string `json:"connect_url"`
	LinkToken  string `json:"link_token,omitempty"`
}

// activeCredentials is the packed account ref the channel resolves at execution.
type activeCredentials struct {
	Ref string `json:"ref"`
}

// Provisioner drives email_inbox resources through the mailbox provider.
type Provisioner struct {
	provider    *mailbox.Provider
	onConnected func(context.Context, Connected)
}

var _ provisioning.Provisioner = (*Provisioner)(nil)

// Provision begins an OAuth connection for the requested toolkit and user. The
// connect URL is sealed as credentials and the resource is parked pending; the
// reconciler drives it to active once the user consents.
func (p *Provisioner) Provision(ctx context.Context, req provisioning.ProvisionRequest) (provisioning.Resource, error) {
	var attrs provisionAttrs
	if len(req.Attributes) > 0 {
		if err := json.Unmarshal(req.Attributes, &attrs); err != nil {
			return provisioning.Resource{}, fmt.Errorf("mailboxbind: parse resource attributes: %w", err)
		}
	}
	toolkit := strings.TrimSpace(attrs.Toolkit)
	user := strings.TrimSpace(attrs.User)
	if toolkit == "" || user == "" {
		return provisioning.Resource{}, fmt.Errorf("mailboxbind: email_inbox requires toolkit and user attributes")
	}

	session, err := p.provider.BeginConnectReturning(ctx, user, toolkit, strings.TrimSpace(attrs.CallbackURL))
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("provision email inbox: %w", err)
	}
	creds, err := json.Marshal(pendingCredentials{ConnectURL: session.AuthURL, LinkToken: session.LinkToken})
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("provision email inbox: marshal credentials: %w", err)
	}
	stored, err := json.Marshal(storedAttrs{Toolkit: toolkit, User: user, ConnectionStatus: "pending", ConnectedBy: strings.TrimSpace(attrs.ConnectedBy)})
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("provision email inbox: marshal attributes: %w", err)
	}
	res := provisioning.Resource{
		ExternalRef: session.ConnectionID,
		Credentials: creds,
		Attributes:  stored,
	}
	return res, fmt.Errorf("complete the OAuth consent at the connect URL: %w", provisioning.ErrPending)
}

// Repair polls a pending connection. Once active it enables the inbound trigger,
// replaces the sealed connect URL with the packed account ref, and records the
// connection id and address; still-pending stays pending.
func (p *Provisioner) Repair(ctx context.Context, h provisioning.Handle) (provisioning.Resource, error) {
	acct, status, err := p.provider.CheckConnection(ctx, h.ExternalRef)
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("repair email inbox: %w", err)
	}

	var attrs storedAttrs
	_ = json.Unmarshal(h.Attributes, &attrs)

	if status != mailbox.ConnectionActive {
		attrs.ConnectionStatus = status.String()
		merged, mErr := json.Marshal(attrs)
		if mErr != nil {
			return provisioning.Resource{}, fmt.Errorf("repair email inbox: marshal attributes: %w", mErr)
		}
		// Credentials nil: keep the sealed connect URL for another consent attempt.
		return provisioning.Resource{Attributes: merged},
			fmt.Errorf("connection %s: %w", status, provisioning.ErrPending)
	}

	// The backend no longer reliably echoes the owning user; the user this
	// resource was provisioned for is the durable identity the trigger, and the
	// packed credential ref, are keyed on.
	if acct.UserID == "" {
		acct.UserID = attrs.User
	}
	if err := p.provider.EnableInbound(ctx, acct); err != nil {
		return provisioning.Resource{}, fmt.Errorf("repair email inbox: enable inbound: %w", err)
	}
	creds, err := json.Marshal(activeCredentials{Ref: mailbox.PackRef(acct)})
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("repair email inbox: marshal credentials: %w", err)
	}
	attrs.ConnectionStatus = "active"
	attrs.ConnectionID = acct.ConnectionID
	// The connected address is the reply destination for the RFC bridge. The
	// backend has deprecated echoing user ids, so the operator-supplied user is
	// the durable source when it is the mailbox address; the echoed id is only a
	// fallback.
	switch {
	case strings.Contains(attrs.User, "@"):
		attrs.Address = attrs.User
	case strings.Contains(acct.UserID, "@"):
		attrs.Address = acct.UserID
	default:
		// API-connected mailboxes are owned by an organization id, not an
		// address, so ask the mailbox itself. The address only drives reply-to
		// and display, so a failed lookup must not strand a working
		// connection; it leaves the address empty instead.
		if address, err := p.provider.AccountAddress(ctx, acct); err == nil {
			attrs.Address = address
		}
	}
	merged, err := json.Marshal(attrs)
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("repair email inbox: marshal attributes: %w", err)
	}
	if p.onConnected != nil && attrs.ConnectedBy != "" {
		p.onConnected(ctx, Connected{OrgID: h.OrgID, ConnectedBy: attrs.ConnectedBy, Toolkit: attrs.Toolkit, ConnectionID: acct.ConnectionID})
	}
	return provisioning.Resource{Credentials: creds, Attributes: merged}, nil
}

// Suspend is record-only: the entitlement gate blocks execution, and the
// connection is left intact so Resume can bring it back without re-consent.
func (p *Provisioner) Suspend(_ context.Context, _ provisioning.Handle) error {
	return nil
}

// Release revokes the connected account. Idempotent: an already-gone connection
// reports success.
func (p *Provisioner) Release(ctx context.Context, h provisioning.Handle) error {
	if h.ExternalRef == "" {
		return nil
	}
	if err := p.provider.Disconnect(ctx, h.ExternalRef); err != nil {
		return fmt.Errorf("release email inbox: %w", err)
	}
	return nil
}
