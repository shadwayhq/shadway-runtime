package mailout

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Error codes an email operation settles with.
const (
	codeStopped  = "stopped"
	codeBadInput = "bad_input"
	codeFailed   = "failed"
	codeUnknown  = "send_unknown"
)

// Driver sends scheduled emails. It waits until the email's time, takes any
// edit a person made, adds the footer, and sends through the executor under
// the loop's own idempotency key, so a re-drive after a crash cannot send it
// twice.
type Driver struct {
	out *Outbox
}

var _ operation.LoopDriver = (*Driver)(nil)

// NewDriver builds the email driver over the outbox whose executor sends.
func NewDriver(out *Outbox) *Driver { return &Driver{out: out} }

// Kind names the operations this driver runs.
func (d *Driver) Kind() string { return Kind }

// Mode is ModeLoop.
func (d *Driver) Mode() operation.Mode { return operation.ModeLoop }

// Drive waits for the email's time, then sends it.
func (d *Driver) Drive(ctx context.Context, h *operation.Handle) error {
	op := h.Op()
	if op.Status == storage.OpQueued {
		if err := h.Transition(ctx, storage.OpRunning, "waiting to send"); err != nil {
			return err
		}
	}
	var b bounds
	if err := json.Unmarshal(op.Bounds, &b); err != nil || b.EmailID == "" {
		return h.Settle(ctx, storage.OpFailed, codeBadInput, "The scheduled email could not be read.", nil)
	}
	store := d.out.store
	e, err := store.GetJobEmailByID(ctx, b.EmailID)
	if err != nil {
		return err
	}
	if h.Stopped() && e.Status == storage.EmailStatusScheduled {
		if e, err = store.StopJobEmail(ctx, e.OrgID, e.Mode, e.ID, ""); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	if done, err := settleFinished(ctx, h, e); done || err != nil {
		return err
	}
	if e.Status == storage.EmailStatusScheduled && e.SendAt != nil && d.out.clock.Now().Before(*e.SendAt) {
		return h.DeferReDrive(ctx, *e.SendAt)
	}
	if len(b.Newcomers) > 0 {
		approved, err := d.askFirst(ctx, h, b, e)
		if err != nil || !approved {
			return err
		}
		if e, err = store.GetJobEmailByID(ctx, e.ID); err != nil {
			return err
		}
	}
	claimed, err := store.ClaimJobEmailSend(ctx, e.ID)
	if errors.Is(err, storage.ErrNotFound) {
		// Stopped between the read and the claim.
		e, err = store.GetJobEmailByID(ctx, e.ID)
		if err != nil {
			return err
		}
		_, err = settleFinished(ctx, h, e)
		return err
	}
	if err != nil {
		return err
	}
	req, err := d.out.finalRequest(ctx, b, claimed)
	if err != nil {
		return err
	}
	out, err := d.out.inner.Execute(sending(ctx), req)
	if err != nil {
		return err
	}
	if !out.DeferUntil.IsZero() {
		return h.DeferReDrive(ctx, out.DeferUntil)
	}
	res := out.Result
	switch {
	case res.Indeterminate:
		why := "It isn't clear whether the email left. Check the sent folder before sending it again."
		if _, err := store.MarkJobEmailFailed(ctx, e.ID, why); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		return h.Settle(ctx, storage.OpFailed, codeUnknown, why, nil)
	case !res.OK:
		why := failureText(res)
		if _, err := store.MarkJobEmailFailed(ctx, e.ID, why); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		return h.Settle(ctx, storage.OpFailed, codeFailed, "It could not be sent: "+why, nil)
	}
	sent, err := store.MarkJobEmailSent(ctx, e.ID, sentOf(res, claimed, d.out.clock))
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	return h.Settle(ctx, storage.OpCompleted, "", "Sent to "+strings.Join(sent.Recipients, ", ")+".", outcome(sent, res))
}

// settleFinished settles the operation of an email that will not be sent
// again: stopped, failed, or already sent.
func settleFinished(ctx context.Context, h *operation.Handle, e storage.JobEmail) (bool, error) {
	switch e.Status {
	case storage.EmailStatusStopped:
		return true, h.Settle(ctx, storage.OpFailed, codeStopped, "Not sent: a person stopped it before it left.", nil)
	case storage.EmailStatusFailed:
		return true, h.Settle(ctx, storage.OpFailed, codeFailed, "It could not be sent: "+e.Error, nil)
	case storage.EmailStatusScheduled, storage.EmailStatusSending:
		return false, nil
	}
	return true, h.Settle(ctx, storage.OpCompleted, "", "Sent.", outcome(e, shadway.Result{}))
}

// finalRequest is the request as it leaves: the authorized one, with the
// subject and body as they stand now (a person may have edited them) and the
// footer under the body.
func (o *Outbox) finalRequest(ctx context.Context, b bounds, e storage.JobEmail) (req channel.ExecuteRequest, err error) {
	req = b.Request
	body, err := o.cipher.OpenFor(secrets.JobEmailBodyPurpose(e.OrgID, e.Mode, e.ID), e.BodyCiphertext)
	if err != nil {
		return req, err
	}
	tm, err := o.store.LoadMandateForTask(ctx, e.TaskID)
	if err != nil {
		return req, err
	}
	f, err := o.footerFor(ctx, e, tm.CreatedBy)
	if err != nil {
		return req, err
	}
	params := maps.Clone(req.Action.Params)
	params["body"] = f.apply(string(body), e.BodyHTML)
	if _, ok := params["html"]; ok || e.BodyHTML {
		// A person's edit is plain text even when the model wrote HTML.
		params["html"] = e.BodyHTML
	}
	if _, ok := params["subject"]; ok && e.Subject != "" {
		params["subject"] = e.Subject
	}
	req.Action.Params = params
	return req, nil
}

// sentOf reads what the provider reported. Mailbox sends report a message and
// thread id; Shadway-address sends report Resend's id and the RFC id.
func sentOf(res shadway.Result, e storage.JobEmail, clock shadway.Clock) storage.JobEmailSend {
	str := func(k string) string { s, _ := res.Output[k].(string); return s }
	sent := storage.JobEmailSend{
		ThreadID: str("thread_id"), FromAddress: e.FromAddress, At: clock.Now(),
		RFCMessageID: str("rfc_message_id"),
	}
	if e.SenderKind == storage.EmailSenderShadway {
		sent.ProviderMessageID = str("message_id")
	} else {
		sent.MessageID = str("message_id")
	}
	if from := str("from"); from != "" {
		sent.FromAddress = bareAddress(from)
	}
	if sent.ThreadID == "" {
		sent.ThreadID = e.ThreadID
	}
	return sent
}

// outcome is what the job is woken with: the provider's output, so it can
// reply on the thread, plus the email's id.
func outcome(e storage.JobEmail, res shadway.Result) []byte {
	out := map[string]any{}
	maps.Copy(out, res.Output)
	out["email_id"] = e.ID
	out["status"] = e.Status
	if e.ThreadID != "" {
		out["thread_id"] = e.ThreadID
	}
	raw, _ := json.Marshal(out)
	return raw
}

func failureText(res shadway.Result) string {
	if why, ok := res.Output["reason"].(string); ok && why != "" {
		return why
	}
	if res.Err != "" {
		return res.Err
	}
	return "the mail provider refused it"
}

// askFirst holds an email to someone new until the job owner approves it,
// in a workspace that only emails people it knows. It reports whether the
// email may leave now; false with no error means it is waiting or settled.
// An approval may carry the person's rewrite, which replaces the draft.
func (d *Driver) askFirst(ctx context.Context, h *operation.Handle, b bounds, e storage.JobEmail) (bool, error) {
	store := d.out.store
	effs, err := store.ListRecentOperationEffects(ctx, h.Op().ID, 1)
	if err != nil {
		return false, err
	}
	if len(effs) == 0 {
		params, _ := json.Marshal(map[string]any{"action": b.Request.Action.Name, "audience": b.Newcomers})
		eff, ok, retryAt, err := h.ClaimEffect(ctx, operation.EffectProposal{
			Kind: "send", Params: params, Progress: "Asking before emailing someone new",
		})
		if err != nil {
			return false, err
		}
		if !retryAt.IsZero() {
			return false, h.DeferReDrive(ctx, retryAt)
		}
		if !ok {
			return false, h.Settle(ctx, storage.OpFailed, codeFailed, "It could not be sent: the job is out of budget.", nil)
		}
		draft := maps.Clone(b.Request.Action.Params)
		body, err := d.out.cipher.OpenFor(secrets.JobEmailBodyPurpose(e.OrgID, e.Mode, e.ID), e.BodyCiphertext)
		if err != nil {
			return false, err
		}
		draft["body"], draft["subject"] = string(body), e.Subject
		fields, _ := json.Marshal(map[string]any{"action": b.Request.Action.Name, "params": draft, "audience": b.Newcomers})
		question := "Email " + strings.Join(b.Newcomers, ", ") + " for the first time?"
		_, err = h.RequestEffectApproval(ctx, eff, question, fields)
		return false, err
	}
	switch effs[0].Status {
	case storage.EffectClaimed:
		return false, nil
	case storage.EffectDenied:
		if _, err := store.StopJobEmail(ctx, e.OrgID, e.Mode, e.ID, ""); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
		return false, h.Settle(ctx, storage.OpFailed, codeStopped, "Not sent: the job owner said no to emailing someone new.", nil)
	}
	raw, err := store.OperationApprovalDecision(ctx, h.Op().ID)
	if err != nil {
		return false, err
	}
	var dec approvedEdit
	if raw != nil && json.Unmarshal(raw, &dec) == nil && dec.EmailEdit != nil && dec.EmailEdit.Body != "" && e.Status == storage.EmailStatusScheduled {
		sealed, err := d.out.cipher.SealFor(secrets.JobEmailBodyPurpose(e.OrgID, e.Mode, e.ID), []byte(dec.EmailEdit.Body))
		if err != nil {
			return false, err
		}
		subject := e.Subject
		if dec.EmailEdit.Subject != "" {
			subject = dec.EmailEdit.Subject
		}
		if _, err := store.EditJobEmail(ctx, e.OrgID, e.Mode, e.ID, subject, sealed, dec.DecidedBy); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
	}
	return true, nil
}
