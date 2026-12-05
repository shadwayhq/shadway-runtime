package mailbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	netmail "net/mail"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
)

// KindReceived is the one inbound event kind this provider emits: a new
// message arrived on a watched conversation.
const KindReceived = "mailbox.received"

// payloadBodyLimit caps the body text carried in an event payload. The full
// message stays durably readable via email.read_thread; the payload is a
// compact summary for the ledger and the next prompt (the loop clips history
// notes at 2KB — staying well under keeps the other fields intact).
const payloadBodyLimit = 1024

// maxWebhookBodyBytes bounds work before JSON parsing and follow-up fetches.
// The edge should enforce its own HTTP limit too; this provider-side check is
// defense in depth for direct Translator callers.
const maxWebhookBodyBytes = 1 << 20

// providerName is the adapter identity recorded on every emitted event —
// the capability, per the provider standard, so the ingress dedupe namespace
// survives a vendor swap.
const providerName = "mailbox"

// translator is the ingress half. It verifies before parsing, and emits the
// webhook-id HEADER as ProviderEventID — the value documented stable across
// the vendor's redeliveries, which is what makes the router's dedupe correct.
type translator struct {
	secret  string
	mailers map[string]mailer
}

var _ provider.Translator = (*translator)(nil)

// Translate turns one raw webhook delivery into the SDK's RawEvent.
// ok=false with a nil error means "authentic but not routed" (an
// unrecognized trigger): the edge acknowledges and drops. An error means the
// delivery could not be judged or completed (bad signature, malformed body,
// follow-up fetch failed): the edge returns 5xx so the vendor redelivers.
func (tr *translator) Translate(ctx context.Context, hdr http.Header, body []byte, now time.Time) (ingress.RawEvent, bool, error) {
	if tr.secret == "" {
		return ingress.RawEvent{}, false, errors.New("mailbox: ingress is not configured (no webhook secret)")
	}
	if len(body) > maxWebhookBodyBytes {
		return ingress.RawEvent{}, false, fmt.Errorf("mailbox: webhook body exceeds %d-byte limit", maxWebhookBodyBytes)
	}
	deliveryID := hdr.Get("webhook-id")
	if deliveryID == "" {
		return ingress.RawEvent{}, false, errors.New("mailbox: missing webhook-id header")
	}
	if err := composio.VerifyWebhook(tr.secret, deliveryID,
		hdr.Get("webhook-timestamp"), hdr.Get("webhook-signature"), body, now); err != nil {
		return ingress.RawEvent{}, false, err
	}

	env, err := composio.ParseEnvelope(body)
	if err != nil {
		return ingress.RawEvent{}, false, err
	}
	inbound, ok, err := composio.ParseTrigger(env)
	if err != nil || !ok {
		return ingress.RawEvent{}, false, err
	}

	// A message the mailbox authored is not a counterparty reply, even when it
	// lands back in the INBOX — which it does when the recipient forwards to this
	// address, when the mailbox is on a list it posts to, or when it cc's itself.
	// Waking a task on its own words sends the agent chasing a phantom reply, so
	// self-authored deliveries are acknowledged and dropped before they become an
	// event. Authorship is decided on the header sender, which is where a forward
	// preserves the original author, not on Gmail's SENT label (a forwarded copy
	// carries INBOX, not SENT).
	if selfAuthored(inbound.Account, inbound.Message.From) {
		return ingress.RawEvent{}, false, nil
	}

	msg := inbound.Message
	if inbound.NeedsFetch {
		// An id-only delivery (realtime push): complete it through the
		// account's mailer. The read is idempotent, so performing it before
		// the router's dedupe is safe — merely redundant on a redelivery.
		m, found := tr.mailers[inbound.Account.Toolkit]
		if !found {
			return ingress.RawEvent{}, false, fmt.Errorf("mailbox: no mailer for toolkit %q", inbound.Account.Toolkit)
		}
		fetched, fetchErr := m.FetchMessage(ctx, inbound.Account, msg.MessageID)
		if fetchErr != nil {
			// Without the content there is nothing to correlate on; let the
			// vendor redeliver rather than emit an empty event.
			return ingress.RawEvent{}, false, fetchErr
		}
		fetched.MessageID = msg.MessageID
		msg = fetched
	}

	bodyText, _ := clipUTF8Bytes(msg.BodyText, payloadBodyLimit)

	return ingress.RawEvent{
		Provider:        providerName,
		ProviderEventID: deliveryID,
		Capability:      "mailbox",
		Kind:            KindReceived,
		CorrelationKeys: correlationKeys(inbound.Account, msg),
		Payload: map[string]any{
			"thread_id":      msg.ThreadID,
			"message_id":     msg.MessageID,
			"rfc_message_id": msg.RFCMessageID,
			"from":           msg.From,
			"to":             msg.To,
			"subject":        msg.Subject,
			"body_text":      bodyText,
			"sent_at":        msg.SentAt.UTC().Format(time.RFC3339),
		},
		Proof:      "mailbox://message/" + msg.MessageID,
		ReceivedAt: now,
	}, true, nil
}

// selfAuthored reports whether an inbound message was written by the mailbox
// itself. It compares the header sender's address to the connection's own
// identity, which for a mailbox connection is the mailbox address. The compare
// is case-insensitive and tolerant of a "Name <addr>" sender; an account whose
// identity is not an address (no "@") can never match, so the check is inert
// rather than wrong for such connections.
func selfAuthored(acct Account, from string) bool {
	owner := strings.ToLower(strings.TrimSpace(acct.UserID))
	if !strings.Contains(owner, "@") {
		return false
	}
	sender := from
	if addr, err := netmail.ParseAddress(from); err == nil {
		sender = addr.Address
	}
	return strings.EqualFold(strings.TrimSpace(sender), owner)
}

// maxCorrelationRefs bounds how many References-header ancestors become
// correlation keys. The direct parent (In-Reply-To) is the reliable bridge; a
// runaway References chain is a forgeable, unbounded input, so only the most
// recent few are kept as a fallback.
const maxCorrelationRefs = 5

// correlationKeys builds the typed lookup keys for an inbound message. The
// account key scopes the search to one tenant's mailbox before any id is
// trusted — In-Reply-To and References are attacker-controllable email input,
// so they can only ever wake a task within the mailbox that actually received
// the message. Remaining keys are ordered most-specific first: the toolkit's
// own thread, then the RFC parent that bridges a cross-provider send, then the
// References ancestry, then the message's own id.
func correlationKeys(acct Account, msg Message) []string {
	keys := make([]string, 0, 4+maxCorrelationRefs)
	if acct.ConnectionID != "" {
		keys = append(keys, "account:"+acct.ConnectionID)
	}
	if msg.ThreadID != "" {
		keys = append(keys, "thread:"+msg.ThreadID)
	}
	if msg.InReplyTo != "" {
		keys = append(keys, "rfc822:"+msg.InReplyTo)
	}
	for i, ref := range msg.References {
		if i >= maxCorrelationRefs {
			break
		}
		keys = append(keys, "rfc822:"+ref)
	}
	keys = append(keys, "message:"+msg.MessageID)
	return keys
}
