package threads

import (
	"context"
	"errors"
	"slices"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// mailboxCapabilities are the managed mailbox actions a delegated mandate gets
// when the proposal showed a connected mailbox. They match the actions the
// runtime activates for managed tenants.
var mailboxCapabilities = []string{"mailbox.send", "mailbox.reply", "mailbox.read_thread"}

// ConnectedMailbox is the workspace mailbox a proposal will use, shown on the
// card so the person sees which inbox the work sends from before Start.
type ConnectedMailbox struct {
	Source  string `json:"source"`
	Address string `json:"address,omitempty"`
}

// InboxOwners finds the inbox a person connected. *storage.Store satisfies it.
type InboxOwners interface {
	OwnedActiveResource(ctx context.Context, orgID, mode, resourceType, actorID string) (storage.ManagedResource, error)
}

// mailboxGrant is what a launch adds to the mandate for a connected mailbox.
type mailboxGrant struct {
	Source       string
	Capabilities []string
}

// connectedMailbox returns the mailbox source of the inbox actorID connected,
// or nil when they have none. A job sends as the person who starts it, so a
// teammate's inbox is never offered, even when it is the only one connected.
func (s *Service) connectedMailbox(ctx context.Context, orgID, mode, actorID string) (*ConnectedMailbox, error) {
	if actorID == "" || s.deps.Inboxes == nil {
		return nil, nil
	}
	inbox, err := s.deps.Inboxes.OwnedActiveResource(ctx, orgID, mode, "email_inbox", actorID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	page, err := s.deps.Sources.List(ctx, orgID, mode, 100, "")
	if err != nil {
		return nil, err
	}
	for _, si := range page.Sources {
		inst := si.Instance
		// Every connected mailbox, Gmail or Outlook, is cataloged as a gmail
		// source whose connection is its managed resource.
		if string(inst.Kind) == "gmail" && string(inst.Status) == "active" && inst.ConnectionID == inbox.ID && inst.ID != "" {
			return &ConnectedMailbox{Source: inst.ID, Address: inst.DisplayName}, nil
		}
	}
	return nil, nil
}

// launchMailbox decides the mailbox grant for a Start. It grants only the
// mailbox the approved card displayed, and only while that source is still
// active: a mailbox connected after the person reviewed the card was never
// shown to them, so it is not silently added. Actions the workspace cannot run
// are left out rather than failing the launch.
func (s *Service) launchMailbox(ctx context.Context, orgID, mode, actorID string, summary *Summary) (*mailboxGrant, error) {
	if summary == nil || summary.Mailbox == nil {
		return nil, nil
	}
	current, err := s.connectedMailbox(ctx, orgID, mode, actorID)
	if err != nil {
		return nil, err
	}
	if current == nil || current.Source != summary.Mailbox.Source {
		return nil, nil
	}
	// Start grants authority, so it reads the catalog fresh, not from the
	// proposal cache.
	available, err := s.fetchCapabilities(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	grant := &mailboxGrant{Source: current.Source}
	for _, name := range mailboxCapabilities {
		if slices.ContainsFunc(available, func(c Capability) bool {
			return c.Name == name && selectable(c)
		}) {
			grant.Capabilities = append(grant.Capabilities, name)
		}
	}
	return grant, nil
}

// mailboxCanDo is the card line naming the mailbox the work will use.
func mailboxCanDo(mailbox ConnectedMailbox) string {
	if mailbox.Address == "" {
		return "Use your connected mailbox"
	}
	return "Use your mailbox " + mailbox.Address
}

// withMailbox returns capabilities plus the grant's, without duplicates and
// without aliasing the input. A job that can send from the starter's own inbox
// loses the platform sender: two ways to send would leave the choice of sender,
// and so whose name is on the email, to the model.
func withMailbox(capabilities []string, grant *mailboxGrant) []string {
	out := slices.Clone(capabilities)
	if grant == nil {
		return out
	}
	for _, name := range grant.Capabilities {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if slices.Contains(grant.Capabilities, "mailbox.send") {
		out = slices.DeleteFunc(out, func(name string) bool { return name == "email.send" })
	}
	return out
}
