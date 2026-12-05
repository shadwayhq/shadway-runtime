package mailout

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Inbound kinds this layer reads.
const (
	kindReceived = "mailbox.received"
	// kindReplied is a reply Resend received at a Shadway or custom-domain
	// address. Its payload has the same shape as a mailbox reply's.
	kindReplied    = "email.received"
	kindDelivered  = "email.delivered"
	kindBounced    = "email.bounced"
	kindComplained = "email.complained"
	kindFailed     = "email.failed"
	kindSuppressed = "email.suppressed"
)

// readTimeout bounds reading a reply in full; the preview stands in when the
// inbox is slower than this.
const readTimeout = 8 * time.Second

// Recording wraps the ingress recorder so a routed delivery event or reply
// also updates the job's email record. The record is written after the
// event, under the same idempotent delivery, so a retried delivery converges.
type Recording struct {
	inner ingress.Recorder
	out   *Outbox
}

var _ ingress.Recorder = (*Recording)(nil)

// NewRecording wraps inner. A nil outbox leaves inner unchanged.
func NewRecording(inner ingress.Recorder, out *Outbox) ingress.Recorder {
	if out == nil {
		return inner
	}
	return &Recording{inner: inner, out: out}
}

// Record records the event, then what it means for the job's emails.
func (r *Recording) Record(ctx context.Context, ev shadway.ExternalEvent) error {
	if err := r.inner.Record(ctx, ev); err != nil {
		return err
	}
	if ev.TaskID == "" {
		return nil
	}
	return r.out.Observe(ctx, ev)
}

// Observe applies one routed event to the job's emails: a delivery event
// moves a Shadway-address email on, and a reply in a mailbox is recorded on
// the job and marks the email it answers.
func (o *Outbox) Observe(ctx context.Context, ev shadway.ExternalEvent) error {
	switch ev.Kind {
	case kindDelivered, kindBounced, kindComplained, kindFailed, kindSuppressed:
		return o.delivery(ctx, ev)
	case kindReceived, kindReplied:
		return o.received(ctx, ev)
	}
	return nil
}

func (o *Outbox) delivery(ctx context.Context, ev shadway.ExternalEvent) error {
	id, _ := ev.Payload["message_id"].(string)
	if id == "" {
		return nil
	}
	e, err := o.store.GetJobEmailByProviderID(ctx, id)
	if errors.Is(err, storage.ErrNotFound) {
		// Notification and invitation email share the account; they have no
		// job record.
		return nil
	}
	if err != nil {
		return err
	}
	reason, _ := ev.Payload["reason"].(string)
	status := map[string]string{
		kindDelivered: storage.EmailStatusDelivered, kindBounced: storage.EmailStatusBounced,
		kindComplained: storage.EmailStatusComplained, kindFailed: storage.EmailStatusBounced,
		kindSuppressed: storage.EmailStatusBounced,
	}[ev.Kind]
	if _, err := o.store.AdvanceJobEmailStatus(ctx, e.ID, status, ev.ReceivedAt, reason); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if status == storage.EmailStatusDelivered {
		return nil
	}
	// A bounced address will not start working, and someone who marked mail
	// as spam did not want it: neither gets another email from a job.
	why := storage.SuppressBounced
	if ev.Kind == kindComplained {
		why = storage.SuppressAsked
	}
	return o.suppress(ctx, e, e.Recipients, why)
}

func (o *Outbox) received(ctx context.Context, ev shadway.ExternalEvent) error {
	tm, err := o.store.LoadMandateForTask(ctx, ev.TaskID)
	if err != nil {
		return err
	}
	str := func(k string) string { s, _ := ev.Payload[k].(string); return s }
	threadID, from, subject, body := str("thread_id"), str("from"), str("subject"), str("body_text")
	var answered *storage.JobEmail
	if threadID != "" {
		e, err := o.store.LatestOutboundOnThread(ctx, tm.OrgID, tm.Mode, threadID)
		if err == nil {
			answered = &e
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	if answered == nil {
		if refs := stringList(ev.Payload["in_reply_to"]); len(refs) > 0 {
			e, err := o.store.OutboundAnsweredBy(ctx, tm.OrgID, tm.Mode, refs)
			switch {
			case err == nil:
				answered = &e
			case !errors.Is(err, storage.ErrNotFound):
				return err
			}
		}
	}
	if ev.Kind == kindReplied && (answered == nil || !addressedTo(ev.Payload["to"], answered.FromAddress)) {
		// A reply to a Shadway address is recorded only beside the email it
		// answers, and only when it came back to the address that sent it.
		return nil
	}
	bounce := isBounceNotice(from, subject)
	if bounce && answered == nil {
		// A mail server's notice may start its own thread: it reports the
		// newest email the inbox sent to the address it names.
		if to := failedRecipient(body); to != "" {
			if mbox, err := o.store.LatestOutboundTo(ctx, tm.OrgID, tm.Mode, bareAddress(firstString(ev.Payload["to"])), to, ev.ReceivedAt.Add(-72*time.Hour)); err == nil {
				answered = &mbox
			}
		}
	}

	to := firstString(ev.Payload["to"])
	stored, isHTML := o.readFull(ctx, ev.Provider, tm.OrgID, tm.Mode, bareAddress(to), str("message_id"), body)
	senderKind := storage.EmailSenderMailbox
	if ev.Kind == kindReplied {
		senderKind = answered.SenderKind
	}
	emailID := ids.New("eml")
	sealed, err := o.cipher.SealFor(secrets.JobEmailBodyPurpose(tm.OrgID, tm.Mode, emailID), []byte(stored))
	if err != nil {
		return fmt.Errorf("mailout: seal received body: %w", err)
	}
	in := storage.JobEmail{
		ID: emailID, OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID, TaskID: ev.TaskID,
		Direction: storage.EmailIn, Action: ev.Kind, IdempotencyKey: "in:" + ev.Provider + ":" + ev.ProviderEventID,
		SenderKind: senderKind, FromAddress: bareAddress(from), FromName: displayName(from),
		Recipients: []string{bareAddress(to)}, Subject: subject, BodyCiphertext: sealed, BodyHTML: isHTML,
		ThreadID: threadID, MessageID: str("message_id"), RFCMessageID: str("rfc_message_id"),
		Status: storage.EmailStatusReceived, SentAt: &ev.ReceivedAt,
	}
	if answered != nil {
		in.ReplyToEmailID = answered.ID
		in.BatchID = answered.BatchID
	}
	if _, inserted, err := o.store.InsertJobEmail(ctx, in); err != nil || !inserted {
		return err
	}
	if answered == nil {
		return nil
	}
	switch {
	case bounce:
		if _, err := o.store.AdvanceJobEmailStatus(ctx, answered.ID, storage.EmailStatusBounced, ev.ReceivedAt, subject); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		return o.suppress(ctx, *answered, answered.Recipients, storage.SuppressBounced)
	case isAutoReply(subject):
		// An out-of-office is not an answer; the email stays as it was.
		return nil
	}
	if _, err := o.store.AdvanceJobEmailStatus(ctx, answered.ID, storage.EmailStatusReplied, ev.ReceivedAt, ""); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if asksToStop(body) {
		return o.suppress(ctx, *answered, []string{from}, storage.SuppressAsked)
	}
	return nil
}

// readFull reads a reply as its sender wrote it: the HTML when there is
// some, else the whole text. Reading is best-effort; when the inbox can't be
// reached the clipped preview the event carried is what's kept.
func (o *Outbox) readFull(ctx context.Context, provider, orgID, mode, inbox, messageID, preview string) (string, bool) {
	if o.reader == nil || inbox == "" || messageID == "" {
		return preview, false
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	m, err := o.reader.ReadMessage(ctx, provider, orgID, mode, inbox, messageID)
	switch {
	case err != nil:
		return preview, false
	case m.HTML != "":
		return m.HTML, true
	case len(m.Text) > len(preview):
		return m.Text, false
	}
	return preview, false
}

// addressedTo reports whether a recipient list includes addr.
func addressedTo(to any, addr string) bool {
	for _, x := range stringList(to) {
		if strings.EqualFold(bareAddress(x), addr) {
			return true
		}
	}
	return false
}

// firstString reads the first address of a recipient list, which arrives as
// a string or, from a decoded payload, a list.
func firstString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []string:
		if len(t) > 0 {
			return t[0]
		}
	case []any:
		if len(t) > 0 {
			s, _ := t[0].(string)
			return s
		}
	}
	return ""
}

func (o *Outbox) suppress(ctx context.Context, e storage.JobEmail, addrs []string, why string) error {
	for _, a := range addrs {
		addr := bareAddress(a)
		if addr == "" {
			continue
		}
		if _, err := o.store.AddEmailSuppression(ctx, e.OrgID, e.Mode, storage.EmailSuppression{
			Address: addr, Reason: why, SourceEmailID: e.ID,
		}); err != nil {
			return err
		}
	}
	return nil
}

// isBounceNotice reports a mail server's delivery failure notice.
func isBounceNotice(from, subject string) bool {
	local, _, _ := strings.Cut(bareAddress(from), "@")
	if local == "mailer-daemon" || local == "postmaster" {
		return true
	}
	s := strings.ToLower(subject)
	return strings.Contains(s, "delivery status notification (failure)") ||
		strings.Contains(s, "undeliverable:") || strings.Contains(s, "mail delivery failed") ||
		strings.Contains(s, "returned mail:")
}

// failedRecipient finds the address a bounce notice reports, from the lines
// mail servers write it on.
func failedRecipient(body string) string {
	for _, line := range strings.Split(body, "\n") {
		l := strings.ToLower(line)
		if !strings.Contains(l, "@") {
			continue
		}
		for _, marker := range []string{"final-recipient:", "original-recipient:", "wasn't delivered to", "couldn't be delivered to", "could not be delivered to", "to these recipients"} {
			if !strings.Contains(l, marker) {
				continue
			}
			for _, f := range strings.Fields(line) {
				f = strings.Trim(f, "<>;,.()'\"")
				f = strings.TrimPrefix(strings.ToLower(f), "rfc822;")
				if strings.Contains(f, "@") {
					return bareAddress(f)
				}
			}
		}
	}
	return ""
}

func isAutoReply(subject string) bool {
	s := strings.ToLower(subject)
	for _, p := range []string{"automatic reply", "auto-reply", "autoreply", "out of office", "out of the office", "abwesenheitsnotiz"} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// asksToStop reports a reply asking not to be emailed again. It reads only
// the reply's own text above any quoted email, and only phrases that say so
// plainly, so a reply that mentions stopping something else is not one.
func asksToStop(body string) bool {
	own := strings.ToLower(ownText(body))
	for _, p := range []string{
		"unsubscribe", "stop emailing me", "stop sending me", "stop contacting me", "remove me from",
		"take me off", "do not email me", "don't email me", "do not contact me", "don't contact me",
	} {
		if strings.Contains(own, p) {
			return true
		}
	}
	return false
}

// ownText is a reply's text above the quoted email it answers.
func ownText(body string) string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, ">") || (strings.HasPrefix(t, "On ") && strings.HasSuffix(t, "wrote:")) ||
			strings.HasPrefix(t, "From:") || t == "-----Original Message-----" {
			break
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func displayName(raw string) string {
	if a, err := mail.ParseAddress(raw); err == nil {
		return a.Name
	}
	return ""
}
