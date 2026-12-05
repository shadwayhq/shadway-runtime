// Package mailout is the email layer between a job's loop and the email
// providers (docs/EMAIL.md). Every email a job sends is recorded, waits a
// short time so a person watching can edit or stop it, leaves at a paced slot
// inside sending hours and under the address's daily limit, and goes out with
// the sender's signature and, to anyone outside the workspace, a line saying
// an AI wrote it.
//
// Rules run first: mailout sits inside rulehold, so an email a rule asks
// about is held there, and once approved it passes through here like any
// other.
package mailout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/execution"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Kind is the operation an email waits and sends in.
const Kind = "email.send"

// The actions that send an email.
const (
	ActionMailboxSend  = "mailbox.send"
	ActionMailboxReply = "mailbox.reply"
	ActionEmailSend    = "email.send"
)

// ErrCodeSuppressed is the result code of an email to someone on the
// do-not-email list.
const ErrCodeSuppressed = "do_not_email"

// batchWindow is how close together same-subject emails from one job must be
// scheduled to read as one send.
const batchWindow = 15 * time.Minute

// Executor runs an authorized action against its channel.
type Executor interface {
	Execute(ctx context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error)
}

// Cipher seals and opens email bodies.
type Cipher interface {
	SealFor(purpose string, plaintext []byte) ([]byte, error)
	OpenFor(purpose string, blob []byte) ([]byte, error)
}

// Outbox is the executor a job's emails go through. Everything that is not an
// email passes straight to the executor it wraps.
type Outbox struct {
	inner  Executor
	store  *storage.Store
	cipher Cipher
	clock  shadway.Clock
	files  *JobFiles
	reader MessageReader
}

// MessageReader reads a received email in full from where it arrived: the
// connected inbox for a mailbox reply, Resend for a reply to a Shadway
// address. The event that announces a reply carries only a clipped plain-text
// preview, which is right for the job but not for a person reading it.
type MessageReader interface {
	ReadMessage(ctx context.Context, provider, orgID, mode, inbox, messageID string) (FullMessage, error)
}

// FullMessage is a received email's text and, when it has one, its HTML.
type FullMessage struct {
	Text string
	HTML string
}

var _ Executor = (*Outbox)(nil)

// New wraps inner with the email layer.
func New(inner Executor, store *storage.Store, cipher Cipher, clock shadway.Clock) *Outbox {
	return &Outbox{inner: inner, store: store, cipher: cipher, clock: clock}
}

// WithFiles names where the files an email attaches are read from, so its
// record lists them. It returns the outbox.
func (o *Outbox) WithFiles(f *JobFiles) *Outbox {
	o.files = f
	return o
}

// WithReader names where a reply is read in full, so its record keeps the
// whole message as the sender wrote it. It returns the outbox.
func (o *Outbox) WithReader(r MessageReader) *Outbox {
	o.reader = r
	return o
}

// Sends reports whether an action sends an email.
func Sends(name string) bool {
	return name == ActionMailboxSend || name == ActionMailboxReply || name == ActionEmailSend
}

// bounds is a scheduled email, kept in its operation's bounds: the request as
// the job's gateway authorized it, and the email it records. It carries no
// secret; the executor resolves credentials when the email is sent.
type bounds struct {
	Request channel.ExecuteRequest `json:"request"`
	EmailID string                 `json:"email_id"`
	// Newcomers are recipients outside the workspace it has never emailed,
	// in a workspace that asks the job owner before emailing anyone new.
	Newcomers []string `json:"newcomers,omitempty"`
}

type driverKey struct{}

// sending marks a context as the driver's own send, which goes straight to
// the provider.
func sending(ctx context.Context) context.Context { return context.WithValue(ctx, driverKey{}, true) }

func isSending(ctx context.Context) bool { v, _ := ctx.Value(driverKey{}).(bool); return v }

// Execute records an email and schedules it, or refuses it when a recipient
// is on the do-not-email list.
func (o *Outbox) Execute(ctx context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	a := req.Action
	if !Sends(a.Name) || req.Decision.Verdict != shadway.Allow || isSending(ctx) {
		return o.inner.Execute(ctx, req)
	}
	taskID := recipebind.TaskIDFromKey(req.IdempotencyKey)
	if taskID == "" {
		return o.inner.Execute(ctx, req)
	}
	tm, err := o.store.LoadMandateForTask(ctx, taskID)
	if errors.Is(err, storage.ErrNotFound) {
		return o.inner.Execute(ctx, req)
	}
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	// A replay of a send already scheduled returns the same email.
	if e, err := o.store.GetJobEmailByKey(ctx, req.IdempotencyKey); err == nil {
		return scheduled(e), nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return channel.ExecuteOutcome{}, err
	}

	msg := messageOf(a)
	editedBy, err := o.applyApprovedEdit(ctx, req.IdempotencyKey, &msg)
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	if msg.subject == "" && msg.threadID != "" {
		// A reply reuses its thread's subject; the record shows it as sent.
		if prev, err := o.store.LatestOutboundOnThread(ctx, tm.OrgID, tm.Mode, msg.threadID); err == nil {
			msg.subject = replySubject(prev.Subject)
		}
	}
	suppressed, err := o.store.SuppressedAmong(ctx, tm.OrgID, tm.Mode, msg.everyone())
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	if len(suppressed) > 0 {
		return refused(ErrCodeSuppressed, strings.Join(suppressed, ", ")+
			" asked not to get email from this workspace, so they're on its do-not-email list. Reach them another way or ask a person."), nil
	}
	// One-shot and protected values exist only for the call the loop makes
	// now, so an email carrying them cannot wait.
	if req.EphemeralInputRef != "" || len(a.ProtectedDisclosures) > 0 || len(a.PendingProtectedDisclosures) > 0 {
		return o.inner.Execute(ctx, req)
	}

	from, err := o.senderOf(ctx, req.CredentialRef)
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	settings, err := o.store.GetEmailSettings(ctx, tm.OrgID, tm.Mode)
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	now := o.clock.Now()
	sendAt, err := o.slot(ctx, tm, from.address, msg.to, settings, now)
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	batch := ""
	if a.Name != ActionMailboxReply && msg.subject != "" {
		if batch, err = o.store.OpenBatchFor(ctx, tm.OrgID, tm.Mode, taskID, msg.subject, now.Add(-batchWindow)); err != nil {
			return channel.ExecuteOutcome{}, err
		}
	}

	emailID := ids.New("eml")
	sealed, err := o.cipher.SealFor(secrets.JobEmailBodyPurpose(tm.OrgID, tm.Mode, emailID), []byte(msg.body))
	if err != nil {
		return channel.ExecuteOutcome{}, fmt.Errorf("mailout: seal body: %w", err)
	}
	var newcomers []string
	if settings.Audience == storage.EmailAudienceKnown {
		if newcomers, err = o.newcomers(ctx, tm.OrgID, tm.Mode, from, msg.everyone()); err != nil {
			return channel.ExecuteOutcome{}, err
		}
	}
	raw, err := json.Marshal(bounds{Request: req, EmailID: emailID, Newcomers: newcomers})
	if err != nil {
		return channel.ExecuteOutcome{}, fmt.Errorf("mailout: encode bounds: %w", err)
	}
	sum := sha256.Sum256(raw)
	// The operation's key is the loop's key under its own prefix: an email a
	// rule held and a person approved already has a rules.hold operation
	// under the bare key.
	op, _, err := o.store.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: "email:" + req.IdempotencyKey, OrgID: tm.OrgID, Mode: tm.Mode,
		TaskID: taskID, MandateID: tm.MandateID, AgentID: tm.AgentID,
		Kind: Kind, RunMode: storage.RunModeLoop, Objective: a.Name,
		Bounds: raw, RequestHash: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	var b bounds
	if err := json.Unmarshal(op.Bounds, &b); err == nil && b.EmailID != "" {
		emailID = b.EmailID
	}
	e, _, err := o.store.InsertJobEmail(ctx, storage.JobEmail{
		ID: emailID, OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID, TaskID: taskID,
		OperationID: op.ID, BatchID: batch, Direction: storage.EmailOut, Action: a.Name,
		IdempotencyKey: req.IdempotencyKey, SenderKind: from.kind, FromAddress: from.address,
		FromName: from.name, Recipients: msg.to, Cc: msg.cc, Subject: msg.subject,
		BodyCiphertext: sealed, BodyHTML: msg.html, ThreadID: msg.threadID,
		Attachments: o.describe(ctx, req.IdempotencyKey, stringList(a.Params["attachments"])),
		Status:      storage.EmailStatusScheduled, SendAt: &sendAt,
	})
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	if editedBy != "" && e.EditedAt == nil {
		// The person's edit is the email now; record it as theirs.
		if e, err = o.store.EditJobEmail(ctx, e.OrgID, e.Mode, e.ID, e.Subject, e.BodyCiphertext, editedBy); err != nil {
			return channel.ExecuteOutcome{}, err
		}
	}
	return scheduled(e), nil
}

// approvedEdit is the draft a person rewrote when they approved an email a
// rule held, carried in their answer's decision.
type approvedEdit struct {
	DecidedBy string `json:"decided_by"`
	EmailEdit *struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
	} `json:"email_edit"`
}

// applyApprovedEdit replaces the draft with the person's edit, when they
// approved it with one, and returns who edited it.
func (o *Outbox) applyApprovedEdit(ctx context.Context, key string, m *message) (string, error) {
	raw, err := o.store.ApprovedEmailDecision(ctx, key)
	if err != nil || raw == nil {
		return "", err
	}
	var d approvedEdit
	if err := json.Unmarshal(raw, &d); err != nil || d.EmailEdit == nil {
		return "", nil
	}
	if d.EmailEdit.Body != "" {
		m.body, m.html = d.EmailEdit.Body, false
	}
	if d.EmailEdit.Subject != "" && m.subject != "" {
		m.subject = d.EmailEdit.Subject
	}
	return d.DecidedBy, nil
}

// sender is the address an email leaves from.
type sender struct {
	kind    string
	address string
	name    string
}

// senderOf reads the address of the resource a credential ref names, without
// opening its credential.
func (o *Outbox) senderOf(ctx context.Context, ref string) (sender, error) {
	if ref == "" {
		return sender{}, nil
	}
	orgID, mode, resourceID, err := execution.ResourceOfRef(ref)
	if err != nil {
		return sender{}, err
	}
	res, err := o.store.GetManagedResource(ctx, resourceID, orgID, mode)
	if err != nil {
		return sender{}, fmt.Errorf("mailout: read sender %s: %w", resourceID, err)
	}
	var attrs struct {
		Address     string `json:"address"`
		FromAddress string `json:"from_address"`
	}
	// Attributes only describe the sender; unreadable ones leave the address
	// blank, which the record shows as unknown rather than failing a send.
	_ = json.Unmarshal(res.Attributes, &attrs)
	if res.ResourceType == "email_sender" {
		return sender{kind: storage.EmailSenderShadway, address: attrs.FromAddress}, nil
	}
	return sender{kind: storage.EmailSenderMailbox, address: attrs.Address}, nil
}

// message is the part of an email action this layer reads and rewrites.
type message struct {
	to       []string
	cc       []string
	bcc      []string
	subject  string
	body     string
	html     bool
	threadID string
}

func messageOf(a shadway.Action) message {
	m := message{
		to: stringList(a.Params["to"]), cc: stringList(a.Params["cc"]), bcc: stringList(a.Params["bcc"]),
	}
	m.subject, _ = a.Params["subject"].(string)
	m.body, _ = a.Params["body"].(string)
	m.html, _ = a.Params["html"].(bool)
	m.threadID, _ = a.Params["thread_id"].(string)
	return m
}

// everyone is every recipient, lower-cased, the way the do-not-email list
// stores them.
func (m message) everyone() []string {
	var out []string
	for _, list := range [][]string{m.to, m.cc, m.bcc} {
		for _, r := range list {
			if addr := bareAddress(r); addr != "" && !slices.Contains(out, addr) {
				out = append(out, addr)
			}
		}
	}
	return out
}

// stringList reads a string list param, which arrives as []string or []any.
func stringList(v any) []string {
	switch t := v.(type) {
	case []string:
		return slices.Clone(t)
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if t != "" {
			return []string{t}
		}
	}
	return nil
}

// scheduled is the result the loop gets for a scheduled email: it keeps
// working, and the operation wakes it once the email has left.
func scheduled(e storage.JobEmail) channel.ExecuteOutcome {
	waiting := "Sends unless someone stops it."
	sendsAt := ""
	if e.SendAt != nil {
		sendsAt = e.SendAt.UTC().Format(time.RFC3339)
		waiting = "Sends at " + e.SendAt.UTC().Format("3:04 PM MST") + " unless someone stops it."
	}
	trusted := shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
	return channel.ExecuteOutcome{Result: shadway.Result{
		OK: true,
		Output: map[string]any{
			"email_id": e.ID, "status": e.Status, "sends_at": sendsAt, "operation": e.OperationID, "waiting": waiting,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"email_id": trusted, "status": trusted, "sends_at": trusted, "operation": trusted, "waiting": trusted,
		},
		Operation: &shadway.OperationPlacement{ID: e.OperationID, Kind: Kind, Status: storage.OpQueued},
	}}
}

func refused(code, why string) channel.ExecuteOutcome {
	return channel.ExecuteOutcome{Result: shadway.Result{
		OK: false, Err: code, Output: map[string]any{"reason": why},
		OutputLabels: map[string]shadway.SecurityLabel{
			"reason": {Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic},
		},
	}}
}

func replySubject(s string) string {
	if s == "" || strings.HasPrefix(strings.ToLower(s), "re:") {
		return s
	}
	return "Re: " + s
}

// newcomers are the recipients outside the workspace it has never emailed or
// heard from.
func (o *Outbox) newcomers(ctx context.Context, orgID, mode string, from sender, addrs []string) ([]string, error) {
	domains, err := o.store.ClaimedEmailDomains(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	if d := domainOf(from.address); d != "" && !slices.Contains(consumerDomains, d) && from.kind == storage.EmailSenderMailbox {
		domains = append(domains, d)
	}
	var outside []string
	for _, a := range addrs {
		if !slices.Contains(domains, domainOf(a)) {
			outside = append(outside, a)
		}
	}
	known, err := o.store.EmailedBefore(ctx, orgID, mode, outside)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range outside {
		if !slices.Contains(known, a) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (o *Outbox) describe(ctx context.Context, key string, refs []string) []storage.EmailAttachment {
	if o.files == nil {
		return nil
	}
	return o.files.describe(ctx, key, refs)
}
