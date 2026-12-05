package mailbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

// probeSkew widens the recovery probe's window around the recorded attempt
// time, absorbing clock drift between us and the mailbox provider.
const probeSkew = 2 * time.Minute

// channel is the execute half: it dispatches the declared actions onto the
// account's mailer and owns the idempotency discipline. Shape validation
// happened in the proxy (the bound vocabulary); authorization happened in the
// gateway; what remains here is faithful execution.
//
// Idempotency is store-backed and two-phase, because the current backend
// offers no idempotency key of its own (see doc.go): a SendRecord is written
// BEFORE dispatch (intent) and promoted after (outcome). A replay finds the
// promoted record and returns the recorded result without dispatching; a
// replay that finds an unpromoted record probes the mailbox for the possibly
// landed send and otherwise remains indeterminate. It never dispatches the
// same key again: uncertainty is not permission to duplicate an effect.
type channel struct {
	mailers map[string]mailer
	store   SendStore
	clock   shadway.Clock
	files   FileSource
}

var _ shadway.Channel = (*channel)(nil)

// mailer is the vendor seam (see internal/mail.Mailer, which the backend's
// toolkit adapters implement; the alias keeps this package's code readable).
type mailer = mail.Mailer

// indeterminate classifies a backend error as effect-unknown. It delegates to
// the current backend's taxonomy; at vendor exit this one call site swaps
// with the backend.
func indeterminate(err error) bool { return composio.IsIndeterminate(err) }

func (c *channel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	acct, err := ParseRef(ex.Credentials.Ref)
	if err != nil {
		return shadway.Result{}, err
	}
	m, ok := c.mailers[acct.Toolkit]
	if !ok {
		return shadway.Result{}, fmt.Errorf("mailbox: no mailer for toolkit %q", acct.Toolkit)
	}

	switch ex.Action.Name {
	case ActionSend, ActionReply:
		return c.executeSend(ctx, m, acct, ex)
	case ActionReadThread:
		return c.executeRead(ctx, m, acct, ex)
	case ActionSearch:
		return c.executeSearch(ctx, m, acct, ex)
	case ActionGetAttachment:
		return c.executeGetAttachment(ctx, m, acct, ex)
	default:
		// Unreachable behind the bound vocabulary; kept for direct callers.
		return shadway.Result{}, fmt.Errorf("mailbox: unknown action %q", ex.Action.Name)
	}
}

// executeSend runs the non-idempotent pair under the two-phase discipline.
func (c *channel) executeSend(ctx context.Context, m mailer, acct Account, ex shadway.Execution) (shadway.Result, error) {
	if ex.IdempotencyKey == "" {
		return shadway.Result{}, fmt.Errorf("mailbox: %s requires an idempotency key", ex.Action.Name)
	}

	rec, err := c.store.GetSend(ctx, ex.IdempotencyKey)
	switch {
	case err == nil:
		return c.resumeSend(ctx, m, acct, rec)

	case err != nil && !errors.Is(err, ErrNotFound):
		return shadway.Result{}, err

	default:
		// Claim the key atomically before dispatch. A concurrent loser observes
		// the winner's record and follows the recovery path; it never sends.
		candidate := c.newRecord(acct, ex)
		current, claimed, claimErr := c.store.ClaimSend(ctx, candidate)
		if claimErr != nil {
			return shadway.Result{}, claimErr
		}
		if !claimed {
			return c.resumeSend(ctx, m, acct, current)
		}
		// Use the store's canonical inserted record; a database implementation
		// may normalize timestamps or other persisted representation on write.
		rec = current
	}

	if guard, ok := c.store.(DispatchAuthorizer); ok {
		allowed, err := guard.AuthorizeEmailDispatch(ctx, rec.TaskID, stringList(ex.Action.Params["to"]), stringList(ex.Action.Params["cc"]), stringList(ex.Action.Params["bcc"]))
		if err != nil {
			return shadway.Result{}, err
		}
		if !allowed {
			rec.Status = SendRejected
			rec.ErrorCode = "recipient_not_permitted"
			if err := c.store.PutSend(ctx, rec); err != nil {
				return shadway.Result{}, err
			}
			return rejectedResult(rec), nil
		}
	}
	receipt, sendErr := c.dispatch(ctx, m, acct, ex, rec)
	if sendErr != nil {
		if indeterminate(sendErr) && !errors.Is(sendErr, mail.ErrAttachment) {
			// The record stays SendAttempting: honest state for "maybe sent",
			// and exactly what the reconciler and any replay will probe from.
			return shadway.Result{
				OK:            false,
				Err:           ErrCodeSendIndeterminate,
				Indeterminate: true,
			}, nil
		}
		rec.Status = SendRejected
		rec.ErrorCode = ErrCodeSendRejected
		if err := c.store.PutSend(ctx, rec); err != nil {
			return shadway.Result{}, err
		}
		return rejectedResult(rec), nil
	}
	if receipt.MessageID == "" || (rec.Action == ActionSend && receipt.ThreadID == "") {
		// A success response without durable identity cannot satisfy the output,
		// replay, proof, or ingress-correlation contracts. The request reached the
		// backend, so preserve the intent and reconcile it as effect-unknown.
		return indeterminateResult(), nil
	}

	rec.Status = SendSent
	rec.MessageID = receipt.MessageID
	if receipt.ThreadID != "" {
		rec.ThreadID = receipt.ThreadID
	}
	if err := c.store.PutSend(ctx, rec); err != nil {
		return shadway.Result{}, err
	}
	return sentResult(rec), nil
}

// resumeSend handles a key another execution has already claimed. It may
// adopt a send proven to have landed, but it never resends an uncompleted
// intent: absence inside a search-indexing window and a failed probe are both
// uncertainty, not proof that performing the effect again is safe.
func (c *channel) resumeSend(ctx context.Context, m mailer, acct Account, rec SendRecord) (shadway.Result, error) {
	switch rec.Status {
	case SendSent:
		return sentResult(rec), nil
	case SendRejected:
		return rejectedResult(rec), nil
	case SendAttempting:
		found, err := m.FindSent(ctx, acct, c.probe(rec))
		if err != nil || found == nil || found.MessageID == "" ||
			(rec.Action == ActionSend && found.ThreadID == "") {
			return indeterminateResult(), nil
		}
		rec.Status = SendSent
		rec.MessageID = found.MessageID
		if found.ThreadID != "" {
			rec.ThreadID = found.ThreadID
		}
		if err := c.store.PutSend(ctx, rec); err != nil {
			return shadway.Result{}, err
		}
		return sentResult(rec), nil
	default:
		return shadway.Result{}, fmt.Errorf("mailbox: send record %q has invalid status %q", rec.IdempotencyKey, rec.Status)
	}
}

func indeterminateResult() shadway.Result {
	return shadway.Result{OK: false, Err: ErrCodeSendIndeterminate, Indeterminate: true}
}

func rejectedResult(rec SendRecord) shadway.Result {
	code := rec.ErrorCode
	if code == "" {
		code = ErrCodeSendRejected
	}
	return shadway.Result{OK: false, Err: code}
}

// dispatch performs the actual mailbox call for send or reply.
func (c *channel) dispatch(ctx context.Context, m mailer, acct Account, ex shadway.Execution, rec SendRecord) (SentReceipt, error) {
	out := OutgoingMessage{
		To:       stringList(ex.Action.Params["to"]),
		CC:       stringList(ex.Action.Params["cc"]),
		BCC:      stringList(ex.Action.Params["bcc"]),
		Subject:  stringParam(ex.Action.Params, "subject"),
		BodyText: stringParam(ex.Action.Params, "body"),
		HTML:     boolParam(ex.Action.Params, "html"),
	}
	files, err := c.attachments(ctx, ex)
	if err != nil {
		return SentReceipt{}, err
	}
	out.Files = files
	if ex.Action.Name == ActionReply {
		return m.Reply(ctx, acct, ThreadRef{
			ThreadID:      rec.ThreadID,
			LastMessageID: stringParam(ex.Action.Params, "last_message_id"),
		}, out)
	}
	return m.Send(ctx, acct, out)
}

// executeRead runs the naturally idempotent read: no store interaction.
func (c *channel) executeRead(ctx context.Context, m mailer, acct Account, ex shadway.Execution) (shadway.Result, error) {
	threadID := stringParam(ex.Action.Params, "thread_id")
	thread, err := m.ReadThread(ctx, acct, ThreadRef{ThreadID: threadID})
	if err != nil {
		if indeterminate(err) {
			// A failed READ has no unknown effect, but the transport trouble
			// is worth distinguishing from a definitive refusal for retry
			// ergonomics; either way the read is safe to re-run.
			return shadway.Result{OK: false, Err: ErrCodeReadFailed, Indeterminate: false}, nil
		}
		return shadway.Result{OK: false, Err: ErrCodeReadFailed}, nil
	}

	start := 0
	truncated := false
	if len(thread.Messages) > maxThreadMessages {
		// Keep the newest bounded window; those messages carry the state the
		// planner needs to decide what happens next. Their existing oldest-first
		// order is preserved within the window.
		start = len(thread.Messages) - maxThreadMessages
		truncated = true
	}
	messages := make([]any, 0, len(thread.Messages)-start)
	for _, msg := range thread.Messages[start:] {
		body, clipped := clipUTF8Bytes(msg.BodyText, maxThreadBodyBytes)
		truncated = truncated || clipped
		messages = append(messages, map[string]any{
			"message_id":     msg.MessageID,
			"rfc_message_id": msg.RFCMessageID,
			"from":           msg.From,
			"to":             msg.To,
			"subject":        msg.Subject,
			"body_text":      body,
			"sent_at":        msg.SentAt.UTC().Format(time.RFC3339),
			"attachments":    attachmentList(msg.Attachments),
		})
	}
	return shadway.Result{
		OK: true,
		Output: map[string]any{
			"thread_id": thread.ThreadID,
			"messages":  messages,
			"truncated": truncated,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"thread_id": trustedPublic(),
			"messages":  {Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic},
			"truncated": trustedPublic(),
		},
		Proof: "mailbox://thread/" + threadID,
	}, nil
}

// executeSearch runs the naturally idempotent mailbox search: no store
// interaction. It compiles the structured params to a mail.Search, bounds the
// result, and returns a shortlist of message summaries newest first.
func (c *channel) executeSearch(ctx context.Context, m mailer, acct Account, ex shadway.Execution) (shadway.Result, error) {
	max := intParam(ex.Action.Params, "max_results")
	if max <= 0 || max > maxSearchResults {
		max = 10
	}
	found, err := m.SearchMessages(ctx, acct, Search{
		Query:      stringParam(ex.Action.Params, "query"),
		After:      timeParam(ex.Action.Params, "after"),
		Before:     timeParam(ex.Action.Params, "before"),
		MaxResults: max,
	})
	if err != nil {
		return shadway.Result{OK: false, Err: ErrCodeSearchFailed, Indeterminate: indeterminate(err)}, nil
	}
	truncated := false
	if len(found) > max {
		found = found[:max]
		truncated = true
	}
	messages := make([]any, 0, len(found))
	for _, msg := range found {
		snippet, clipped := clipUTF8Bytes(msg.BodyText, maxSnippetBytes)
		truncated = truncated || clipped
		messages = append(messages, map[string]any{
			"message_id":  msg.MessageID,
			"thread_id":   msg.ThreadID,
			"from":        msg.From,
			"to":          msg.To,
			"subject":     msg.Subject,
			"snippet":     snippet,
			"sent_at":     msg.SentAt.UTC().Format(time.RFC3339),
			"attachments": attachmentList(msg.Attachments),
		})
	}
	return shadway.Result{
		OK: true,
		Output: map[string]any{
			"messages":  messages,
			"truncated": truncated,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			// Search hits are mailbox content: untrusted, and private until the
			// runtime classifies the fetched object.
			"messages":  {Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPrivate},
			"truncated": trustedPublic(),
		},
		Proof: "mailbox://search",
	}, nil
}

// executeGetAttachment fetches one attachment and returns it as a pending
// artifact for the executor to store. The bytes never enter the Result's
// Output — only a handle does, minted downstream. The declared media type is
// checked against the allowlist before the fetch, so a mandate cannot be
// steered into pulling arbitrary content.
func (c *channel) executeGetAttachment(ctx context.Context, m mailer, acct Account, ex shadway.Execution) (shadway.Result, error) {
	messageID := stringParam(ex.Action.Params, "message_id")
	attachmentID := stringParam(ex.Action.Params, "attachment_id")

	fetched, err := m.FetchAttachment(ctx, acct, messageID, attachmentID)
	if err != nil {
		if errors.Is(err, mail.ErrUnsupported) {
			return shadway.Result{OK: false, Err: ErrCodeAttachmentRejected}, nil
		}
		return shadway.Result{OK: false, Err: ErrCodeAttachmentFailed, Indeterminate: indeterminate(err)}, nil
	}
	defer fetched.Body.Close()

	mediaType := fetched.MediaType
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	if !attachmentMediaAllowed(mediaType) {
		return shadway.Result{OK: false, Err: ErrCodeAttachmentRejected}, nil
	}
	body, err := io.ReadAll(fetched.Body)
	if err != nil {
		return shadway.Result{OK: false, Err: ErrCodeAttachmentFailed}, nil
	}

	pending := artifact.Pending{
		Kind:      artifact.KindEmailAttachment,
		MediaType: mediaType,
		Filename:  fetched.Filename,
		Source: artifact.Source{
			ExternalID: attachmentID,
			URI:        "mailbox://message/" + messageID + "/attachment/" + attachmentID,
		},
		Content: artifact.FromBytes(body),
	}
	return shadway.Result{
		OK:        true,
		Artifacts: []artifact.Pending{pending},
		Output: map[string]any{
			"filename":   fetched.Filename,
			"media_type": mediaType,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			// The artifact handle is added by the executor and labelled there;
			// these metadata fields are untrusted mailbox content.
			"filename":   {Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPrivate},
			"media_type": {Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPrivate},
		},
		Proof: "mailbox://message/" + messageID + "/attachment/" + attachmentID,
	}, nil
}

// attachmentList renders an attachment slice as bounded output objects:
// identity and declared metadata only, never bytes.
func attachmentList(atts []mail.Attachment) []any {
	out := make([]any, 0, len(atts))
	for _, a := range atts {
		out = append(out, map[string]any{
			"attachment_id": a.AttachmentID,
			"filename":      a.Filename,
			"media_type":    a.MediaType,
			"size_bytes":    a.SizeBytes,
		})
	}
	return out
}

// clipUTF8Bytes bounds a string without splitting a UTF-8 code point. The
// boolean reports whether bytes were omitted so callers can preserve that
// fact in their output contract.
func clipUTF8Bytes(s string, limit int) (string, bool) {
	if limit <= 0 || len(s) <= limit {
		return s, false
	}
	end := 0
	for i := range s {
		if i > limit {
			break
		}
		end = i
	}
	return s[:end], true
}

// newRecord captures the intent row for a fresh attempt.
func (c *channel) newRecord(acct Account, ex shadway.Execution) SendRecord {
	return SendRecord{
		IdempotencyKey: ex.IdempotencyKey,
		TaskID:         taskIDFromKey(ex.IdempotencyKey),
		Ref:            PackRef(acct),
		Action:         ex.Action.Name,
		Status:         SendAttempting,
		// A reply's thread identity is known before dispatch; a send's only
		// after. Recording it now is what lets the app correlate an inbound
		// reply that races the receipt.
		ThreadID:    stringParam(ex.Action.Params, "thread_id"),
		To:          stringList(ex.Action.Params["to"]),
		Subject:     stringParam(ex.Action.Params, "subject"),
		AttemptedAt: c.clock.Now().UTC(),
	}
}

// probe builds the recovery search for an unpromoted record: primary
// recipient plus a window around the attempt, subject when the attempt had
// one (replies inherit the thread's and probe without it).
func (c *channel) probe(rec SendRecord) SentProbe {
	var to string
	if len(rec.To) > 0 {
		to = rec.To[0]
	}
	return SentProbe{
		To:      to,
		Subject: rec.Subject,
		After:   rec.AttemptedAt.Add(-probeSkew),
		Before:  c.clock.Now().UTC().Add(probeSkew),
	}
}

// sentResult renders a promoted record as the action's result. Replays MUST
// go through this same constructor so a replayed result is byte-equivalent
// to the original.
func sentResult(rec SendRecord) shadway.Result {
	output := map[string]any{
		"message_id": rec.MessageID,
		"thread_id":  rec.ThreadID,
		"to":         rec.To,
	}
	if rec.Action == ActionSend {
		output["subject"] = rec.Subject
	}
	labels := map[string]shadway.SecurityLabel{
		"message_id": trustedPublic(), "thread_id": trustedPublic(), "to": trustedPublic(),
	}
	if rec.Action == ActionSend {
		labels["subject"] = trustedPublic()
	}
	return shadway.Result{OK: true, Output: output, OutputLabels: labels, Proof: "mailbox://message/" + rec.MessageID}
}

func trustedPublic() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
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

// intParam reads a validated integer param, which the proxy delivers as a
// float64. A missing or non-numeric value reads as zero.
func intParam(params map[string]any, key string) int {
	switch v := params[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}

// timeParam reads an RFC 3339 time param; a missing or unparseable value
// reads as the zero time, which the search treats as an open bound.
func timeParam(params map[string]any, key string) time.Time {
	s, _ := params[key].(string)
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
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

// maxAttachmentBytes bounds one send's files, the most Gmail and Outlook take
// in one message.
const maxAttachmentBytes = 25 << 20

// errAttachments is a send whose files can't be attached: definitive, so the
// send is rejected rather than retried.
var errAttachments = mail.ErrAttachment

// attachments opens the files a send names.
func (c *channel) attachments(ctx context.Context, ex shadway.Execution) ([]OutgoingFile, error) {
	refs := stringList(ex.Action.Params["attachments"])
	if len(refs) == 0 {
		return nil, nil
	}
	if c.files == nil {
		return nil, fmt.Errorf("%w: no file source", errAttachments)
	}
	out := make([]OutgoingFile, 0, len(refs))
	total := 0
	for _, ref := range refs {
		f, err := c.files.Open(ctx, ex.IdempotencyKey, ref)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", errAttachments, ref, err)
		}
		total += len(f.Content)
		if total > maxAttachmentBytes {
			return nil, fmt.Errorf("%w: files over 25 MB in all", errAttachments)
		}
		out = append(out, f)
	}
	return out, nil
}
