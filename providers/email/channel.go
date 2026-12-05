package email

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
)

// idempotencyWindow is how long Resend retains an idempotency key (24 hours).
// Within it, re-POSTing the same key is safe — Resend dedupes to one send.
// Beyond it, the key is forgotten, so an unpromoted record can no longer be
// safely re-dispatched and settles as effect-unknown instead.
const idempotencyWindow = 24 * 60 * 60 // seconds

// channel is the execute half: it dispatches email.send onto Resend and reads
// delivery state for email.get_delivery, owning the idempotency discipline.
// Shape validation happened in the proxy; authorization in the gateway; what
// remains here is faithful execution.
//
// Sends are store-backed and two-phase. Unlike the mailbox provider, Resend
// offers a native idempotency key, so the store is not the only defense against
// duplicates — the loop's key is forwarded to Resend as its Idempotency-Key and
// Resend dedupes a same-key, same-payload retry. The store persists the
// canonical request (to prove replay payload equality), the outcome (so a
// definitive rejection replays), and the identifiers the app correlates on.
type channel struct {
	client *resend.Client
	store  SendStore
	clock  shadway.Clock
	files  FileSource
}

var _ shadway.Channel = (*channel)(nil)

func (c *channel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	sender, err := parseSender(ex.Credentials.Ref)
	if err != nil {
		return shadway.Result{}, err
	}
	// Secret is a per-task BYO Resend key when present; empty falls back to the
	// deployment's platform key held by the client. Used and dropped here — never
	// stored on the shared channel, never in the Result.
	apiKey := ex.Credentials.Secret
	switch ex.Action.Name {
	case ActionSend:
		return c.executeSend(ctx, apiKey, sender, ex)
	case ActionGetDelivery:
		return c.executeGetDelivery(ctx, apiKey, ex)
	default:
		// Unreachable behind the bound vocabulary; kept for direct callers.
		return shadway.Result{}, fmt.Errorf("email: unknown action %q", ex.Action.Name)
	}
}

// executeSend runs the non-idempotent send under the two-phase discipline.
func (c *channel) executeSend(ctx context.Context, apiKey string, sender Sender, ex shadway.Execution) (shadway.Result, error) {
	if ex.IdempotencyKey == "" {
		return shadway.Result{}, fmt.Errorf("email: %s requires an idempotency key", ex.Action.Name)
	}
	candidate := c.newRecord(sender, ex)

	rec, err := c.store.GetSend(ctx, ex.IdempotencyKey)
	switch {
	case err == nil:
		return c.resume(ctx, apiKey, sender, rec, candidate, ex)
	case !errors.Is(err, ErrNotFound):
		return shadway.Result{}, err
	default:
		current, claimed, claimErr := c.store.ClaimSend(ctx, candidate)
		if claimErr != nil {
			return shadway.Result{}, claimErr
		}
		if !claimed {
			return c.resume(ctx, apiKey, sender, current, candidate, ex)
		}
		return c.dispatch(ctx, apiKey, current, true, ex)
	}
}

// resume handles a key already present in the store. A completed record replays
// its recorded outcome; an unpromoted record within the idempotency window is
// re-dispatched (Resend dedupes) after proving the incoming payload matches;
// beyond the window it is effect-unknown and never re-dispatched.
func (c *channel) resume(ctx context.Context, apiKey string, sender Sender, rec, candidate SendRecord, ex shadway.Execution) (shadway.Result, error) {
	// A replay MUST reproduce the original payload — the loop re-drives the same
	// logical action. A different payload under the same key is a wiring bug, not
	// a resend; refuse it as a definitive integrity failure whatever the record's
	// state, rather than dispatch a mismatched send or return a result for a
	// request that was never made.
	if candidate.RequestHash != rec.RequestHash {
		return integrityRejectedResult(), nil
	}
	switch rec.Status {
	case SendSent:
		return sentResult(rec), nil
	case SendRejected:
		return rejectedResult(rec), nil
	case SendAttempting:
		if c.clock.Now().UTC().Sub(rec.AttemptedAt).Seconds() >= idempotencyWindow {
			// The vendor no longer remembers the key, so a re-POST could duplicate.
			// Honest "maybe sent"; reconciliation probes from here.
			return indeterminateResult(), nil
		}
		return c.dispatch(ctx, apiKey, rec, false, ex)
	default:
		return shadway.Result{}, fmt.Errorf("email: send record %q has invalid status %q", rec.IdempotencyKey, rec.Status)
	}
}

// dispatch performs the Resend POST for an attempting record and promotes it.
// Within the idempotency window a replay reaches here with the same key, and
// Resend returns the original id rather than sending twice. From is fixed on
// the record at claim time, so a replay's sender cannot drift.
func (c *channel) dispatch(ctx context.Context, apiKey string, rec SendRecord, fresh bool, ex shadway.Execution) (shadway.Result, error) {
	if guard, ok := c.store.(DispatchAuthorizer); ok {
		allowed, err := guard.AuthorizeEmailDispatch(ctx, rec.TaskID, rec.To, rec.CC, rec.BCC)
		if err != nil {
			return shadway.Result{}, err
		}
		if !allowed {
			if !fresh {
				return indeterminateResult(), nil
			}
			return c.persistRejection(ctx, rec, "recipient_not_permitted")
		}
	}
	req := resend.SendRequest{
		From:    rec.From,
		To:      rec.To,
		CC:      rec.CC,
		BCC:     rec.BCC,
		ReplyTo: rec.ReplyTo,
		Subject: rec.Subject,
	}
	if rec.HTML {
		req.HTML = rec.Body
	} else {
		req.Text = rec.Body
	}
	files, err := c.attachments(ctx, ex)
	if err != nil {
		if !fresh {
			return indeterminateResult(), nil
		}
		return c.persistRejection(ctx, rec, ErrCodeSendRejected)
	}
	req.Attachments = files

	res, err := c.client.Send(ctx, apiKey, rec.IdempotencyKey, req)
	if err != nil {
		return c.classifySendError(ctx, rec, err)
	}
	if res.ID == "" {
		// A 2xx without an id cannot satisfy the output, replay, proof, or
		// correlation contracts. The request reached Resend, so preserve the
		// intent and reconcile it as effect-unknown.
		return indeterminateResult(), nil
	}

	rec.Status = SendSent
	rec.MessageID = res.ID
	rec.RFCMessageID = c.enrich(ctx, apiKey, rec) // best-effort; empty stays enrich-only
	if err := c.store.PutSend(ctx, rec); err != nil {
		return shadway.Result{}, err
	}
	return sentResult(rec), nil
}

// classifySendError maps a Resend send failure to the closed Result.Err set,
// persisting a definitive rejection so a replay returns the same outcome.
func (c *channel) classifySendError(ctx context.Context, rec SendRecord, err error) (shadway.Result, error) {
	switch {
	case resend.IsConcurrentIdempotent(err):
		// The first request with this key is still in flight. Do not adopt or
		// resend; surface a transient Go error so the durable step retries and
		// the winner settles the outcome.
		return shadway.Result{}, fmt.Errorf("email: concurrent send in progress: %w", err)
	case resend.IsIdempotencyMismatch(err):
		return c.persistRejection(ctx, rec, ErrCodeSendRejected)
	case resend.IsRateLimited(err):
		// No effect; safe to retry. Leave the record attempting so a retry
		// re-dispatches under the same key.
		return shadway.Result{OK: false, Err: ErrCodeRateLimited}, nil
	case resend.IsIndeterminate(err):
		// Effect unknown (timeout, 5xx). Record stays attempting: honest state
		// for "maybe sent", exactly what the reconciler and any replay probe.
		return indeterminateResult(), nil
	default:
		return c.persistRejection(ctx, rec, ErrCodeSendRejected)
	}
}

func (c *channel) persistRejection(ctx context.Context, rec SendRecord, code string) (shadway.Result, error) {
	rec.Status = SendRejected
	rec.ErrorCode = code
	if err := c.store.PutSend(ctx, rec); err != nil {
		return shadway.Result{}, err
	}
	return rejectedResult(rec), nil
}

// enrich resolves the RFC 5322 Message-ID after a send (the POST response
// carries only Resend's id). It is best-effort: a transient GET failure leaves
// the record enrich-only, to be filled by a later reconcile or the email.sent
// webhook — never a reason to re-POST.
func (c *channel) enrich(ctx context.Context, apiKey string, rec SendRecord) string {
	email, err := c.client.GetEmail(ctx, apiKey, rec.MessageID)
	if err != nil {
		return ""
	}
	return canonicalMessageID(email.MessageID)
}

// executeGetDelivery reads a message's delivery disposition. Ownership is
// proven first: the platform key is shared across tenants, so a caller may only
// read a message its own task sent. An unknown or foreign id fails as a read
// error without any Resend call.
func (c *channel) executeGetDelivery(ctx context.Context, apiKey string, ex shadway.Execution) (shadway.Result, error) {
	messageID := stringParam(ex.Action.Params, "message_id")
	rec, err := c.store.GetSendByMessageID(ctx, messageID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return shadway.Result{OK: false, Err: ErrCodeReadFailed}, nil
		}
		return shadway.Result{}, err
	}
	if !owns(rec, ex) {
		// A message the calling task did not send. Refuse without a provider
		// call so a shared key cannot be used to probe another tenant's mail.
		return shadway.Result{OK: false, Err: ErrCodeReadFailed}, nil
	}

	email, err := c.client.GetEmail(ctx, apiKey, messageID)
	if err != nil {
		return shadway.Result{OK: false, Err: ErrCodeReadFailed, Indeterminate: resend.IsIndeterminate(err)}, nil
	}
	return shadway.Result{
		OK: true,
		Output: map[string]any{
			"message_id": messageID,
			"status":     normalizeStatus(email.LastEvent),
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"message_id": trustedPublic(),
			"status":     trustedPublic(),
		},
		Proof: "email://message/" + messageID,
	}, nil
}

// owns reports whether the calling execution sent the record's message. Both
// the task derived from the idempotency key and the sender ref must match, so
// neither a foreign task nor a foreign sender under the same key can read it.
func owns(rec SendRecord, ex shadway.Execution) bool {
	task := taskIDFromKey(ex.IdempotencyKey)
	if task != "" && rec.TaskID != "" && task != rec.TaskID {
		return false
	}
	return rec.Ref == ex.Credentials.Ref
}

// newRecord captures the intent row for a fresh attempt, including the full
// canonical request and its hash.
func (c *channel) newRecord(sender Sender, ex shadway.Execution) SendRecord {
	rec := SendRecord{
		IdempotencyKey: ex.IdempotencyKey,
		TaskID:         taskIDFromKey(ex.IdempotencyKey),
		Ref:            ex.Credentials.Ref,
		Status:         SendAttempting,
		From:           sender.From(),
		To:             stringList(ex.Action.Params["to"]),
		CC:             stringList(ex.Action.Params["cc"]),
		BCC:            stringList(ex.Action.Params["bcc"]),
		ReplyTo:        stringParam(ex.Action.Params, "reply_to"),
		Subject:        stringParam(ex.Action.Params, "subject"),
		Body:           stringParam(ex.Action.Params, "body"),
		HTML:           boolParam(ex.Action.Params, "html"),
		AttemptedAt:    c.clock.Now().UTC(),
	}
	rec.RequestHash = requestHash(rec)
	return rec
}

// requestHash is the SHA-256 over the canonical request fields, in a fixed
// order. It proves a replay reproduces the byte-identical payload before the
// same idempotency key is re-POSTed.
func requestHash(rec SendRecord) string {
	var b strings.Builder
	b.WriteString(rec.From)
	b.WriteByte(0)
	b.WriteString(strings.Join(rec.To, ","))
	b.WriteByte(0)
	b.WriteString(strings.Join(rec.CC, ","))
	b.WriteByte(0)
	b.WriteString(strings.Join(rec.BCC, ","))
	b.WriteByte(0)
	b.WriteString(rec.ReplyTo)
	b.WriteByte(0)
	b.WriteString(rec.Subject)
	b.WriteByte(0)
	b.WriteString(rec.Body)
	b.WriteByte(0)
	if rec.HTML {
		b.WriteByte('h')
	} else {
		b.WriteByte('t')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// --- result constructors ------------------------------------------------------

// sentResult renders a promoted record as email.send's result. Replays MUST go
// through this same constructor so a replayed result matches the original.
func sentResult(rec SendRecord) shadway.Result {
	return shadway.Result{
		OK: true,
		Output: map[string]any{
			"message_id":     rec.MessageID,
			"rfc_message_id": rec.RFCMessageID,
			"from":           rec.From,
			"to":             rec.To,
			"subject":        rec.Subject,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"message_id":     trustedPublic(),
			"rfc_message_id": trustedPublic(),
			"from":           trustedPublic(),
			"to":             trustedPublic(),
			"subject":        trustedPublic(),
		},
		Proof: "email://message/" + rec.MessageID,
	}
}

func rejectedResult(rec SendRecord) shadway.Result {
	code := rec.ErrorCode
	if code == "" {
		code = ErrCodeSendRejected
	}
	return shadway.Result{OK: false, Err: code}
}

func integrityRejectedResult() shadway.Result {
	return shadway.Result{OK: false, Err: ErrCodeSendRejected}
}

func indeterminateResult() shadway.Result {
	return shadway.Result{OK: false, Err: ErrCodeSendIndeterminate, Indeterminate: true}
}

func trustedPublic() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
}

// normalizeStatus maps Resend's last_event onto the exhaustive delivery-status
// set. Engagement events (opened, clicked) are not delivery and normalize to
// delivered; lifecycle-only events (queued, scheduled, canceled) normalize to
// sent — accepted, not yet resolved. An unrecognized event is reported as sent
// rather than invented, keeping the output inside its declared enum.
func normalizeStatus(lastEvent string) string {
	switch lastEvent {
	case "delivered", "opened", "clicked":
		return StatusDelivered
	case "delivery_delayed":
		return StatusDelayed
	case "bounced":
		return StatusBounced
	case "complained":
		return StatusComplained
	case "failed":
		return StatusFailed
	case "suppressed":
		return StatusSuppressed
	default: // sent, queued, scheduled, canceled, "" — accepted, unresolved
		return StatusSent
	}
}

// taskIDFromKey derives the owning task from the loop's key shape
// "exec:{task}:{wake}:{idx}" ("" when the key is foreign).
func taskIDFromKey(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) != 4 || parts[0] != "exec" {
		return ""
	}
	return parts[1]
}

// --- param extraction ---------------------------------------------------------
// The proxy validated shape already; these are nil-safe readers, not policy.

func stringParam(params map[string]any, key string) string {
	s, _ := params[key].(string)
	return s
}

func boolParam(params map[string]any, key string) bool {
	b, _ := params[key].(bool)
	return b
}

// stringList accepts the two shapes a validated string_list arrives in.
func stringList(v any) []string {
	switch list := v.(type) {
	case []string:
		return slices.Clone(list)
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// maxAttachmentBytes bounds one send's files: Resend takes 40 MB a message
// after encoding, and base64 grows the bytes by a third.
const maxAttachmentBytes = 25 << 20

// attachments opens the files a send names, ready for Resend.
func (c *channel) attachments(ctx context.Context, ex shadway.Execution) ([]resend.Attachment, error) {
	refs := stringList(ex.Action.Params["attachments"])
	if len(refs) == 0 {
		return nil, nil
	}
	if c.files == nil {
		return nil, errors.New("email: no file source for attachments")
	}
	out := make([]resend.Attachment, 0, len(refs))
	total := 0
	for _, ref := range refs {
		f, err := c.files.Open(ctx, ex.IdempotencyKey, ref)
		if err != nil {
			return nil, fmt.Errorf("email: open attachment %s: %w", ref, err)
		}
		total += len(f.Content)
		if total > maxAttachmentBytes {
			return nil, errors.New("email: attachments over 25 MB in all")
		}
		out = append(out, resend.Attachment{
			Filename: f.Name, Content: base64.StdEncoding.EncodeToString(f.Content), ContentType: f.MediaType,
		})
	}
	return out, nil
}
