package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/discovery"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailout"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// errInboxNotFound means no connected inbox in the workspace has the address
// a reply arrived at.
var errInboxNotFound = errors.New("app: no connected inbox for that address")

// replyReader reads a reply in full from where it arrived: through the
// Composio connection of the inbox it came to (the one jobs send from), or
// from Resend for a reply to a Shadway or custom-domain address.
type replyReader struct {
	store    *storage.Store
	cipher   *secrets.Cipher
	apiKey   string
	received receivedReader
}

// receivedReader reads an email Resend received.
type receivedReader interface {
	ReadReceived(ctx context.Context, id string) (email.Received, error)
}

var _ mailout.MessageReader = (*replyReader)(nil)

// newReplyReader reads what this deployment can reach. A reply it can't read
// is stored as the event's preview. received is nil without the email
// binding.
func newReplyReader(apiKey string, store *storage.Store, cipher *secrets.Cipher, received receivedReader) mailout.MessageReader {
	if (apiKey == "" || cipher == nil) && received == nil {
		return nil
	}
	return &replyReader{store: store, cipher: cipher, apiKey: apiKey, received: received}
}

func (r *replyReader) ReadMessage(ctx context.Context, provider, orgID, mode, inbox, messageID string) (mailout.FullMessage, error) {
	if provider == "email" {
		if r.received == nil {
			return mailout.FullMessage{}, errInboxNotFound
		}
		m, err := r.received.ReadReceived(ctx, messageID)
		if err != nil {
			return mailout.FullMessage{}, fmt.Errorf("app: read received email %s: %w", messageID, err)
		}
		return mailout.FullMessage{Text: m.Text, HTML: m.HTML}, nil
	}
	if r.apiKey == "" || r.cipher == nil {
		return mailout.FullMessage{}, errInboxNotFound
	}
	rows, err := r.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{
		ResourceTypes: []string{"email_inbox"},
	}, 100, nil, nil)
	if err != nil {
		return mailout.FullMessage{}, err
	}
	for _, row := range rows {
		var attrs struct {
			Address string `json:"address"`
			Toolkit string `json:"toolkit"`
		}
		if json.Unmarshal(row.Attributes, &attrs) != nil || !strings.EqualFold(attrs.Address, inbox) {
			continue
		}
		if row.Status != storage.ResourceActive || len(row.CredentialsCiphertext) == 0 {
			continue
		}
		account, err := r.connectedAccount(row)
		if err != nil {
			return mailout.FullMessage{}, err
		}
		var m discovery.FullMessage
		if attrs.Toolkit == "outlook" {
			m, err = (&discovery.ComposioOutlook{APIKey: r.apiKey, ConnectedAccountID: account}).Full(ctx, messageID)
		} else {
			m, err = (&discovery.ComposioGmail{APIKey: r.apiKey, ConnectedAccountID: account}).Full(ctx, messageID)
		}
		if err != nil {
			return mailout.FullMessage{}, fmt.Errorf("app: read reply %s: %w", messageID, err)
		}
		return mailout.FullMessage{Text: m.Text, HTML: m.HTML}, nil
	}
	return mailout.FullMessage{}, errInboxNotFound
}

// connectedAccount opens an inbox's sealed reference, which is
// "toolkit|composio_user|connected_account" (mailbox.ParseRef).
func (r *replyReader) connectedAccount(row storage.ManagedResource) (string, error) {
	plain, err := r.cipher.OpenFor(secrets.ManagedResourcePurpose(row.OrgID, row.Mode, row.ID, "credentials"), row.CredentialsCiphertext)
	if err != nil {
		return "", fmt.Errorf("app: open inbox credential: %w", err)
	}
	var sealed struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(plain, &sealed); err != nil {
		return "", fmt.Errorf("app: decode inbox credential: %w", err)
	}
	parts := strings.Split(sealed.Ref, "|")
	if len(parts) != 3 || parts[2] == "" {
		return "", errInboxNotFound
	}
	return parts[2], nil
}
