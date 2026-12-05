package mailout

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/execution"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// recordingExecutor stands in for the channels: it records what it sent and
// answers like a mailbox send.
type recordingExecutor struct {
	mu   sync.Mutex
	sent []channel.ExecuteRequest
}

func (e *recordingExecutor) Execute(_ context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, req)
	return channel.ExecuteOutcome{Result: shadway.Result{OK: true, Output: map[string]any{
		"message_id": fmt.Sprintf("msg_%d", len(e.sent)), "thread_id": "thr_1",
	}}}, nil
}

func (e *recordingExecutor) requests() []channel.ExecuteRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]channel.ExecuteRequest(nil), e.sent...)
}

type fixture struct {
	store   *storage.Store
	inner   *recordingExecutor
	out     *Outbox
	orgID   string
	taskID  string
	credRef string
	db      string
}

func setup(t *testing.T) fixture {
	t.Helper()
	db := os.Getenv("SHADWAYD_TEST_DATABASE_URL")
	if db == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	orgID, mandateID := ids.New("org"), ids.New("mnd")
	actorID, agentID, agentRevID, resID := ids.New("act"), ids.New("agt"), ids.New("agr"), ids.New("mr")
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`insert into organizations (id, name, default_api_version, metadata) values ($1,'Acme','2026-08-12','{}')`, []any{orgID}},
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','human','Alex Rivera')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, []any{agentRevID, agentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1,$2,'test',$3,$4,'supplier code','working',$5)`, []any{mandateID, orgID, agentID, agentRevID, actorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		  values ($1,1,$2,'test','{}','{}',$3)`, []any{mandateID, orgID, actorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status) values ($1,$1,$2,'test',1,'running')`, []any{mandateID, orgID}},
		{`insert into managed_resources (id, org_id, mode, resource_type, provider, status, idempotency_key, attributes)
		  values ($1,$2,'test','email_inbox','composio','active',$1,$3)`, []any{resID, orgID, `{"address":"alex@acme.com","toolkit":"gmail"}`}},
		{`insert into person_signatures (actor_id, org_id, title, phone) values ($1,$2,'Head of Operations','+1 (415) 555-0142')`, []any{actorID, orgID}},
	} {
		if _, err := conn.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	cipher, err := secrets.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	inner := &recordingExecutor{}
	return fixture{
		store: store, inner: inner, out: New(inner, store, cipher, systemClock{}), orgID: orgID, taskID: mandateID,
		credRef: execution.BuildCredentialRef(orgID, "test", mandateID, resID), db: db,
	}
}

func (f fixture) send(idx int, to, subject string) channel.ExecuteRequest {
	return channel.ExecuteRequest{
		Capability: "mailbox",
		Action: shadway.Action{
			Name: ActionMailboxSend, Params: map[string]any{"to": []any{to}, "subject": subject, "body": "Hi,\n\nCould you sign it?\n\nThanks,\nAlex"},
			Effect: shadway.EffectWrite, Audience: []string{to},
		},
		Decision: shadway.Decision{Verdict: shadway.Allow}, CredentialRef: f.credRef,
		IdempotencyKey: fmt.Sprintf("exec:%s:%d:0", f.taskID, idx),
	}
}

// drive leases the operation and runs one drive, as the runner would.
func (f fixture) drive(t *testing.T, opID string, n int) storage.Operation {
	t.Helper()
	ctx := context.Background()
	f.exec(t, `update operations set lease_token = $1, lease_expires_at = now() + interval '1 minute' where id = $2`,
		fmt.Sprintf("tok-%d", n), opID)
	op, err := f.store.GetOperation(ctx, opID)
	if err != nil {
		t.Fatal(err)
	}
	h := operation.NewHandle(operation.HandleDeps{Store: f.store, Clock: systemClock{}}, fmt.Sprintf("tok-%d", n), op)
	if err := NewDriver(f.out).Drive(ctx, h); err != nil {
		t.Fatal(err)
	}
	if op, err = f.store.GetOperation(ctx, opID); err != nil {
		t.Fatal(err)
	}
	return op
}

func (f fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

// TestAnEmailWaitsThenLeavesSigned schedules an email, proves nothing leaves
// before its time, then sends it once with the person's edit and the footer.
func TestAnEmailWaitsThenLeavesSigned(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	before := time.Now()

	res, err := f.out.Execute(ctx, f.send(0, "Greta Lind <greta@northwind.com>", "New supplier code"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Result.OK || res.Result.Operation == nil || res.Result.Operation.Kind != Kind {
		t.Fatalf("result = %+v, want a scheduled email", res.Result)
	}
	emailID, _ := res.Result.Output["email_id"].(string)
	e, err := f.store.GetJobEmailByID(ctx, emailID)
	if err != nil {
		t.Fatal(err)
	}
	if e.Status != storage.EmailStatusScheduled || e.FromAddress != "alex@acme.com" || e.SendAt == nil ||
		e.SendAt.Sub(before) < 29*time.Second {
		t.Fatalf("email = %+v, want scheduled ~30s out from alex@acme.com", e)
	}
	replay, err := f.out.Execute(ctx, f.send(0, "Greta Lind <greta@northwind.com>", "New supplier code"))
	if err != nil || replay.Result.Output["email_id"] != emailID {
		t.Fatalf("replay = %+v %v, want the same email", replay.Result, err)
	}

	op := f.drive(t, e.OperationID, 1)
	if len(f.inner.requests()) != 0 || op.Status == storage.OpCompleted {
		t.Fatalf("sent before its time: %d sends, op %s", len(f.inner.requests()), op.Status)
	}

	if _, err := f.store.EditJobEmail(ctx, f.orgID, "test", emailID, "Please sign by Oct 24",
		mustSeal(t, f, e, "Hi Greta,\n\nPlease sign by Oct 24.\n\nThanks,\nAlex"), ""); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `update job_emails set send_at = now() - interval '1 second' where id = $1`, emailID)
	op = f.drive(t, e.OperationID, 2)
	sent := f.inner.requests()
	if len(sent) != 1 || op.Status != storage.OpCompleted {
		t.Fatalf("after its time: %d sends, op %s; want 1, completed", len(sent), op.Status)
	}
	body, _ := sent[0].Action.Params["body"].(string)
	for _, want := range []string{
		"Please sign by Oct 24.", "Alex Rivera\nHead of Operations, Acme\n+1 (415) 555-0142",
		"Written and sent by Shadway, Acme’s AI assistant, for Alex. Replies go to Alex.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
	if sent[0].Action.Params["subject"] != "Please sign by Oct 24" {
		t.Errorf("subject = %v, want the edit", sent[0].Action.Params["subject"])
	}
	if e, _ = f.store.GetJobEmailByID(ctx, emailID); e.Status != storage.EmailStatusSent || e.ThreadID != "thr_1" {
		t.Fatalf("after send = %+v", e)
	}
	f.drive(t, e.OperationID, 3)
	if len(f.inner.requests()) != 1 {
		t.Fatal("a re-drive sent the email again")
	}
}

// TestAWorkspaceCanLeaveOutTheAILine turns the AI line off: the email still
// leaves signed, without the line.
func TestAWorkspaceCanLeaveOutTheAILine(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	set := storage.DefaultEmailSettings
	set.AILine = false
	if _, err := f.store.PutEmailSettings(ctx, f.orgID, "test", "", set); err != nil {
		t.Fatal(err)
	}

	res, err := f.out.Execute(ctx, f.send(0, "Greta Lind <greta@northwind.com>", "New supplier code"))
	if err != nil {
		t.Fatal(err)
	}
	emailID, _ := res.Result.Output["email_id"].(string)
	e, err := f.store.GetJobEmailByID(ctx, emailID)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `update job_emails set send_at = now() - interval '1 second' where id = $1`, emailID)
	f.drive(t, e.OperationID, 1)
	sent := f.inner.requests()
	if len(sent) != 1 {
		t.Fatalf("%d sends, want 1", len(sent))
	}
	body, _ := sent[0].Action.Params["body"].(string)
	if !strings.Contains(body, "Alex Rivera") || strings.Contains(body, "Written and sent by Shadway") {
		t.Fatalf("body = %q, want the signature without the AI line", body)
	}
}

// TestBatchesPaceAndStop sends one subject to three people: they share a
// batch, leave a few seconds apart, and stopping the batch stops what has not
// left.
func TestBatchesPaceAndStop(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	var emails []storage.JobEmail
	for i, to := range []string{"a@northwind.com", "b@brightline.io", "c@kessler.com"} {
		res, err := f.out.Execute(ctx, f.send(i, to, "Reminder: supplier code"))
		if err != nil {
			t.Fatal(err)
		}
		e, err := f.store.GetJobEmailByID(ctx, res.Result.Output["email_id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		emails = append(emails, e)
	}
	if emails[1].BatchID == "" || emails[1].BatchID != emails[2].BatchID {
		t.Fatalf("batches = %q %q, want one shared batch", emails[1].BatchID, emails[2].BatchID)
	}
	if gap := emails[2].SendAt.Sub(*emails[1].SendAt); gap < spacing {
		t.Fatalf("gap = %v, want at least %v", gap, spacing)
	}
	stopped, err := f.store.StopBatchEmails(ctx, f.orgID, "test", emails[1].BatchID, "")
	if err != nil || len(stopped) != 3 {
		t.Fatalf("stopped = %d %v, want 3", len(stopped), err)
	}
	f.exec(t, `update job_emails set send_at = now() - interval '1 second' where batch_id = $1`, emails[1].BatchID)
	op := f.drive(t, emails[0].OperationID, 1)
	if op.Status != storage.OpFailed || len(f.inner.requests()) != 0 {
		t.Fatalf("stopped email: op %s, %d sends", op.Status, len(f.inner.requests()))
	}
}

func TestNoEmailToTheDoNotEmailList(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, err := f.store.AddEmailSuppression(ctx, f.orgID, "test", storage.EmailSuppression{
		Address: "tom@brightline.io", Reason: storage.SuppressAsked,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := f.out.Execute(ctx, f.send(0, "Tom <Tom@Brightline.io>", "Hello"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Result.OK || res.Result.Err != ErrCodeSuppressed {
		t.Fatalf("result = %+v, want refused", res.Result)
	}
}

func TestWithinHours(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	s := storage.DefaultEmailSettings
	cases := []struct {
		name string
		at   time.Time
		want time.Time
	}{
		{"inside", time.Date(2026, 10, 8, 10, 0, 0, 0, berlin), time.Date(2026, 10, 8, 10, 0, 0, 0, berlin)},
		{"before opening", time.Date(2026, 10, 8, 6, 30, 0, 0, berlin), time.Date(2026, 10, 8, 8, 0, 0, 0, berlin)},
		{"after closing", time.Date(2026, 10, 8, 19, 0, 0, 0, berlin), time.Date(2026, 10, 9, 8, 0, 0, 0, berlin)},
		{"friday night", time.Date(2026, 10, 9, 20, 0, 0, 0, berlin), time.Date(2026, 10, 12, 8, 0, 0, 0, berlin)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := withinHours(tc.at, berlin, s); !got.Equal(tc.want) {
				t.Fatalf("withinHours = %v, want %v", got, tc.want)
			}
		})
	}
	if domainZone("lena@haldenfoods.de") == nil || domainZone("ana@kessler.com") != nil {
		t.Fatal("domainZone should place .de and not .com")
	}
}

func mustSeal(t *testing.T, f fixture, e storage.JobEmail, body string) []byte {
	t.Helper()
	sealed, err := f.out.cipher.SealFor(secrets.JobEmailBodyPurpose(e.OrgID, e.Mode, e.ID), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// sendNow schedules and sends one email, returning its record.
func (f fixture) sendNow(t *testing.T, idx int, to string) storage.JobEmail {
	t.Helper()
	ctx := context.Background()
	res, err := f.out.Execute(ctx, f.send(idx, to, "New supplier code"))
	if err != nil {
		t.Fatal(err)
	}
	id := res.Result.Output["email_id"].(string)
	f.exec(t, `update job_emails set send_at = now() - interval '1 second' where id = $1`, id)
	e, _ := f.store.GetJobEmailByID(ctx, id)
	f.drive(t, e.OperationID, 100+idx)
	e, err = f.store.GetJobEmailByID(ctx, id)
	if err != nil || e.Status != storage.EmailStatusSent {
		t.Fatalf("sendNow: %+v %v", e, err)
	}
	return e
}

func (f fixture) inbound(n int, payload map[string]any) shadway.ExternalEvent {
	return shadway.ExternalEvent{
		Provider: "mailbox", ProviderEventID: fmt.Sprintf("evt_%s_%d", f.taskID, n), Capability: "mailbox",
		Kind: kindReceived, TaskID: f.taskID, Payload: payload, ReceivedAt: time.Now(),
	}
}

// TestRepliesAndBouncesMarkTheEmail records a reply on the job, marks the
// email it answers, and treats a mail server's notice as a bounce that puts
// the address on the do-not-email list.
func TestRepliesAndBouncesMarkTheEmail(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	e := f.sendNow(t, 0, "greta@northwind.com")

	reply := f.inbound(1, map[string]any{
		"thread_id": "thr_1", "message_id": "m_r1", "from": "Greta Lind <greta@northwind.com>",
		"to": "alex@acme.com", "subject": "Re: New supplier code", "body_text": "Signed copy attached.\n\nOn Mon, Alex wrote:\n> please stop",
	})
	if err := f.out.Observe(ctx, reply); err != nil {
		t.Fatal(err)
	}
	if err := f.out.Observe(ctx, reply); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetJobEmailByID(ctx, e.ID); got.Status != storage.EmailStatusReplied {
		t.Fatalf("after reply = %s, want replied", got.Status)
	}
	thread, err := f.store.ListThreadEmails(ctx, f.orgID, "test", e.MandateID, "thr_1")
	if err != nil || len(thread) != 2 || thread[1].Direction != storage.EmailIn || thread[1].ReplyToEmailID != e.ID {
		t.Fatalf("thread = %+v %v, want the email and one reply", thread, err)
	}
	if hit, _ := f.store.SuppressedAmong(ctx, f.orgID, "test", []string{"greta@northwind.com"}); len(hit) != 0 {
		t.Fatal("a quoted 'stop' put Greta on the do-not-email list")
	}

	dead := f.sendNow(t, 1, "a.ruiz@kessler.co")
	notice := f.inbound(2, map[string]any{
		"thread_id": "thr_other", "message_id": "m_b1", "from": "Mail Delivery Subsystem <mailer-daemon@googlemail.com>",
		"to": "alex@acme.com", "subject": "Delivery Status Notification (Failure)",
		"body_text": "Address not found\n\nYour message wasn't delivered to a.ruiz@kessler.co because the address couldn't be found.",
	})
	if err := f.out.Observe(ctx, notice); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetJobEmailByID(ctx, dead.ID); got.Status != storage.EmailStatusBounced {
		t.Fatalf("after notice = %s, want bounced", got.Status)
	}
	if hit, _ := f.store.SuppressedAmong(ctx, f.orgID, "test", []string{"a.ruiz@kessler.co"}); len(hit) != 1 {
		t.Fatal("a bounced address is not on the do-not-email list")
	}
}

// TestARepliedShadwayAddressEmailIsMarked takes a reply Resend received at a
// Shadway address: it finds its email by In-Reply-To, lands beside it, and
// marks it replied. One that came to some other address is not recorded.
func TestARepliedShadwayAddressEmailIsMarked(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	e := f.sendNow(t, 0, "greta@northwind.com")
	f.exec(t, `update job_emails set from_address = 'acme-x1y2@mail.shadway.com', sender_kind = 'shadway', rfc_message_id = 'sent-1@mail.shadway.com' where id = $1`, e.ID)

	reply := func(n int, to string) shadway.ExternalEvent {
		return shadway.ExternalEvent{
			Provider: "email", ProviderEventID: fmt.Sprintf("evt_rcv_%s_%d", f.taskID, n), Capability: "email",
			Kind: kindReplied, TaskID: f.taskID, ReceivedAt: time.Now(),
			Payload: map[string]any{
				"thread_id": "", "message_id": fmt.Sprintf("rcv_%d", n), "in_reply_to": []any{"sent-1@mail.shadway.com"},
				"from": "Greta Lind <greta@northwind.com>", "to": []any{to}, "subject": "Re: New supplier code", "body_text": "Signed.",
			},
		}
	}
	if err := f.out.Observe(ctx, reply(1, "someone-else@mail.shadway.com")); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetJobEmailByID(ctx, e.ID); got.Status == storage.EmailStatusReplied {
		t.Fatal("a reply to another address marked the email replied")
	}
	if err := f.out.Observe(ctx, reply(2, "acme-x1y2@mail.shadway.com")); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetJobEmailByID(ctx, e.ID); got.Status != storage.EmailStatusReplied {
		t.Fatalf("after reply = %s, want replied", got.Status)
	}
	emails, err := f.store.ListMandateEmails(ctx, f.orgID, "test", e.MandateID, time.Time{}, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	var in []storage.JobEmail
	for _, x := range emails {
		if x.Direction == storage.EmailIn {
			in = append(in, x)
		}
	}
	if len(in) != 1 || in[0].ReplyToEmailID != e.ID || in[0].SenderKind != storage.EmailSenderShadway || in[0].Recipients[0] != "acme-x1y2@mail.shadway.com" {
		t.Fatalf("received = %+v, want one reply beside the email", in)
	}
}

func TestAsksToStop(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{"Please stop emailing me.", true},
		{"Unsubscribe", true},
		{"Thanks! I'll stop by Thursday.", false},
		{"Got it.\n\nOn Mon, Alex wrote:\n> reply unsubscribe to stop", false},
	}
	for _, tc := range cases {
		if got := asksToStop(tc.body); got != tc.want {
			t.Errorf("asksToStop(%q) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

// TestSomeoneNewWaitsForTheOwner sends to a first-time recipient in a
// workspace that only emails people it knows: the email parks on an approval
// that shows its draft, and once approved with an edit it leaves with that
// edit.
func TestSomeoneNewWaitsForTheOwner(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	set := storage.DefaultEmailSettings
	set.Audience = storage.EmailAudienceKnown
	if _, err := f.store.PutEmailSettings(ctx, f.orgID, "test", "", set); err != nil {
		t.Fatal(err)
	}
	res, err := f.out.Execute(ctx, f.send(0, "mika@fenwick.de", "Supplier code"))
	if err != nil {
		t.Fatal(err)
	}
	id := res.Result.Output["email_id"].(string)
	f.exec(t, `update job_emails set send_at = now() - interval '1 second' where id = $1`, id)
	e, _ := f.store.GetJobEmailByID(ctx, id)
	op := f.drive(t, e.OperationID, 1)
	if op.Status != storage.OpWaitingApproval || len(f.inner.requests()) != 0 {
		t.Fatalf("op %s with %d sends, want waiting_approval and none", op.Status, len(f.inner.requests()))
	}
	var fields string
	conn, err := pgx.Connect(ctx, f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if err := conn.QueryRow(ctx, `select fields::text from operation_needs where operation_id = $1`, e.OperationID).Scan(&fields); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fields, "Could you sign it?") || !strings.Contains(fields, "mika@fenwick.de") {
		t.Fatalf("need fields = %s, want the draft", fields)
	}

	f.exec(t, `update operation_effects set status = 'authorized' where operation_id = $1`, e.OperationID)
	f.exec(t, `update operation_needs set status = 'answered', answered_at = now(), decision = '{"approved":true,"email_edit":{"body":"Hi Mika, please sign."}}' where operation_id = $1`, e.OperationID)
	f.exec(t, `update operations set status = 'running' where id = $1`, e.OperationID)
	op = f.drive(t, e.OperationID, 2)
	sent := f.inner.requests()
	if len(sent) != 1 || op.Status != storage.OpCompleted {
		t.Fatalf("after approval: %d sends, op %s", len(sent), op.Status)
	}
	if body, _ := sent[0].Action.Params["body"].(string); !strings.HasPrefix(body, "Hi Mika, please sign.") {
		t.Fatalf("body = %q, want the approved edit", body)
	}

	// Mika is known now: the next email leaves without asking.
	res, err = f.out.Execute(ctx, f.send(1, "mika@fenwick.de", "Thanks"))
	if err != nil {
		t.Fatal(err)
	}
	next, _ := f.store.GetJobEmailByID(ctx, res.Result.Output["email_id"].(string))
	f.exec(t, `update job_emails set send_at = now() - interval '1 second' where id = $1`, next.ID)
	if op = f.drive(t, next.OperationID, 3); op.Status != storage.OpCompleted {
		t.Fatalf("known recipient: op %s, want completed", op.Status)
	}
}

type fakeArtifacts struct{}

func (fakeArtifacts) Get(_ context.Context, _ artifact.Scope, id string) (artifact.Artifact, error) {
	if id != "art_code" {
		return artifact.Artifact{}, errors.New("no such file")
	}
	return artifact.Artifact{ID: id, Filename: "code.pdf", MediaType: "application/pdf", SizeBytes: 8}, nil
}

func (f fakeArtifacts) Open(ctx context.Context, s artifact.Scope, id string) (io.ReadCloser, artifact.Artifact, error) {
	a, err := f.Get(ctx, s, id)
	if err != nil {
		return nil, artifact.Artifact{}, err
	}
	return io.NopCloser(strings.NewReader("%PDF-1.7")), a, nil
}

// TestAttachedFilesAreTheJobsOwn lists an email's files on its record and
// opens them for the send, by the job the send's key names.
func TestAttachedFilesAreTheJobsOwn(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	files := NewJobFiles(f.store)
	files.SetArtifacts(fakeArtifacts{})
	f.out.WithFiles(files)
	req := f.send(0, "greta@northwind.com", "Code")
	req.Action.Params["attachments"] = []any{"art_code"}
	res, err := f.out.Execute(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := f.store.GetJobEmailByID(ctx, res.Result.Output["email_id"].(string))
	if len(e.Attachments) != 1 || e.Attachments[0].Name != "code.pdf" {
		t.Fatalf("attachments = %+v", e.Attachments)
	}
	file, err := files.Open(ctx, req.IdempotencyKey, "art_code")
	if err != nil || string(file.Content) != "%PDF-1.7" || file.Name != "code.pdf" {
		t.Fatalf("open = %+v %v", file, err)
	}
	if _, err := files.Open(ctx, "not-a-job-key", "art_code"); err == nil {
		t.Fatal("a key that names no job opened a file")
	}
}
