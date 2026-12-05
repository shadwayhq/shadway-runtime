package mailbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

// fakeMailer scripts the seam directly — channel semantics are proven here
// without HTTP; the wire mapping has its own tests in internal/composio.
type fakeMailer struct {
	sends      int
	replies    int
	reads      int
	probes     int
	sendErr    error
	receipt    mail.Receipt
	probeFound *mail.Receipt
	probeErr   error
	lastProbe  mail.Probe
	fetches    int
	fetchFound *mail.Receipt
	fetchErr   error
	lastFetch  string
	thread     mail.Thread
	searches   int
	lastSearch mail.Search
	found      []mail.Message
	searchErr  error
	attaches   int
	attachment mail.AttachmentContent
	attachErr  error
}

func (f *fakeMailer) Send(_ context.Context, _ mail.Account, _ mail.Outgoing) (mail.Receipt, error) {
	f.sends++
	return f.receipt, f.sendErr
}

func (f *fakeMailer) Reply(_ context.Context, _ mail.Account, _ mail.ThreadRef, _ mail.Outgoing) (mail.Receipt, error) {
	f.replies++
	return f.receipt, f.sendErr
}

func (f *fakeMailer) ReadThread(_ context.Context, _ mail.Account, t mail.ThreadRef) (mail.Thread, error) {
	f.reads++
	if f.sendErr != nil {
		return mail.Thread{}, f.sendErr
	}
	f.thread.ThreadID = t.ThreadID
	return f.thread, nil
}

func (f *fakeMailer) FindSent(_ context.Context, _ mail.Account, p mail.Probe) (*mail.Receipt, error) {
	f.probes++
	f.lastProbe = p
	return f.probeFound, f.probeErr
}

func (f *fakeMailer) FetchSent(_ context.Context, _ mail.Account, messageID string) (*mail.Receipt, error) {
	f.fetches++
	f.lastFetch = messageID
	return f.fetchFound, f.fetchErr
}

func (f *fakeMailer) FetchMessage(_ context.Context, _ mail.Account, _ string) (mail.Message, error) {
	return mail.Message{}, nil
}

func (f *fakeMailer) SearchMessages(_ context.Context, _ mail.Account, s mail.Search) ([]mail.Message, error) {
	f.searches++
	f.lastSearch = s
	return f.found, f.searchErr
}

func (f *fakeMailer) FetchAttachment(_ context.Context, _ mail.Account, _, _ string) (mail.AttachmentContent, error) {
	f.attaches++
	return f.attachment, f.attachErr
}

// memStore is an in-memory SendStore.
type memStore struct {
	mu      sync.Mutex
	records map[string]SendRecord
	failGet error
	failPut error
}

func newMemStore() *memStore { return &memStore{records: make(map[string]SendRecord)} }

func (s *memStore) GetSend(_ context.Context, key string) (SendRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failGet != nil {
		return SendRecord{}, s.failGet
	}
	rec, ok := s.records[key]
	if !ok {
		return SendRecord{}, ErrNotFound
	}
	return rec, nil
}

func (s *memStore) ClaimSend(_ context.Context, rec SendRecord) (SendRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failPut != nil {
		return SendRecord{}, false, s.failPut
	}
	if current, ok := s.records[rec.IdempotencyKey]; ok {
		return current, false, nil
	}
	s.records[rec.IdempotencyKey] = rec
	return rec, true, nil
}

func (s *memStore) PutSend(_ context.Context, rec SendRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failPut != nil {
		return s.failPut
	}
	s.records[rec.IdempotencyKey] = rec
	return nil
}

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

var testNow = time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

func newTestChannel(m *fakeMailer, store *memStore) *channel {
	return &channel{
		mailers: map[string]mailer{ToolkitGmail: m},
		store:   store,
		clock:   fixedClock{now: testNow},
	}
}

const testKey = "exec:t-quote-abc:0:0"

func sendExecution() shadway.Execution {
	return shadway.Execution{
		Action: shadway.Action{Name: ActionSend, Params: map[string]any{
			"to":      []string{"supplier@x.com", "cc-me@x.com"},
			"subject": "quote request",
			"body":    "please quote",
		}},
		Credentials:    shadway.Credentials{Ref: "gmail|usr_1|ca_1"},
		IdempotencyKey: testKey,
	}
}

func TestSendRecordsIntentThenOutcome(t *testing.T) {
	t.Parallel()
	m := &fakeMailer{receipt: mail.Receipt{MessageID: "m1", ThreadID: "t1"}}
	store := newMemStore()
	ch := newTestChannel(m, store)

	result, err := ch.Execute(context.Background(), sendExecution())
	if err != nil || !result.OK {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
	if m.sends != 1 {
		t.Fatalf("sends = %d, want 1", m.sends)
	}
	rec := store.records[testKey]
	if rec.Status != SendSent || rec.MessageID != "m1" || rec.ThreadID != "t1" {
		t.Fatalf("record = %+v", rec)
	}
	if rec.TaskID != "t-quote-abc" {
		t.Fatalf("task id derivation = %q", rec.TaskID)
	}
	want := map[string]any{
		"message_id": "m1",
		"thread_id":  "t1",
		"to":         []string{"supplier@x.com", "cc-me@x.com"},
		"subject":    "quote request",
	}
	if !reflect.DeepEqual(result.Output, want) {
		t.Fatalf("Output = %+v, want %+v", result.Output, want)
	}
	if result.Proof != "mailbox://message/m1" {
		t.Fatalf("Proof = %q", result.Proof)
	}
}

// TestSendReplayReturnsRecordedOutcome is the idempotency contract: a
// replayed key returns the original result without touching the mailbox.
func TestSendReplayReturnsRecordedOutcome(t *testing.T) {
	t.Parallel()
	m := &fakeMailer{receipt: mail.Receipt{MessageID: "m1", ThreadID: "t1"}}
	store := newMemStore()
	ch := newTestChannel(m, store)

	first, err := ch.Execute(context.Background(), sendExecution())
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := ch.Execute(context.Background(), sendExecution())
	if err != nil {
		t.Fatal(err)
	}
	if m.sends != 1 {
		t.Fatalf("sends = %d after replay, want 1", m.sends)
	}
	if !reflect.DeepEqual(first, replayed) {
		t.Fatalf("replay diverged:\nfirst  %+v\nreplay %+v", first, replayed)
	}
}

// TestAttemptingRecovery covers the crash window: a record stuck at
// "attempting" makes the channel probe the mailbox. A found send is adopted;
// absence or a failed probe stays indeterminate and never causes an automatic
// duplicate effect.
func TestAttemptingRecovery(t *testing.T) {
	t.Parallel()

	t.Run("probe finds the landed send", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{probeFound: &mail.Receipt{MessageID: "m_landed", ThreadID: "t_landed"}}
		store := newMemStore()
		store.records[testKey] = SendRecord{
			IdempotencyKey: testKey, TaskID: "t-quote-abc", Action: ActionSend,
			Status: SendAttempting, To: []string{"supplier@x.com"}, Subject: "quote request",
			AttemptedAt: testNow.Add(-time.Minute),
		}
		ch := newTestChannel(m, store)

		result, err := ch.Execute(context.Background(), sendExecution())
		if err != nil || !result.OK {
			t.Fatalf("Execute = %+v, %v", result, err)
		}
		if m.sends != 0 {
			t.Fatalf("recovered send was re-dispatched %d times", m.sends)
		}
		if m.probes != 1 {
			t.Fatalf("probes = %d, want 1", m.probes)
		}
		if result.Output["message_id"] != "m_landed" {
			t.Fatalf("Output = %+v", result.Output)
		}
		if got := store.records[testKey]; got.Status != SendSent || got.ThreadID != "t_landed" {
			t.Fatalf("record not promoted: %+v", got)
		}
		// The probe window brackets the recorded attempt, not the replay time.
		if !m.lastProbe.After.Equal(testNow.Add(-time.Minute).Add(-probeSkew)) {
			t.Fatalf("probe window = %+v", m.lastProbe)
		}
	})

	t.Run("probe finds nothing remains indeterminate", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{receipt: mail.Receipt{MessageID: "m2", ThreadID: "t2"}}
		store := newMemStore()
		store.records[testKey] = SendRecord{
			IdempotencyKey: testKey, Action: ActionSend, Status: SendAttempting,
			To: []string{"supplier@x.com"}, Subject: "quote request",
			AttemptedAt: testNow.Add(-time.Minute),
		}
		ch := newTestChannel(m, store)

		result, err := ch.Execute(context.Background(), sendExecution())
		if err != nil || result.OK || !result.Indeterminate {
			t.Fatalf("Execute = %+v, %v", result, err)
		}
		if m.probes != 1 || m.sends != 0 {
			t.Fatalf("probes = %d, sends = %d; want 1 and 0", m.probes, m.sends)
		}
		if got := store.records[testKey]; got.Status != SendAttempting {
			t.Fatalf("record = %+v", got)
		}
	})

	t.Run("probe failure remains indeterminate", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{probeErr: errors.New("probe broke"), receipt: mail.Receipt{MessageID: "m3"}}
		store := newMemStore()
		store.records[testKey] = SendRecord{
			IdempotencyKey: testKey, Action: ActionSend, Status: SendAttempting,
			To: []string{"supplier@x.com"}, AttemptedAt: testNow.Add(-time.Minute),
		}
		ch := newTestChannel(m, store)

		result, err := ch.Execute(context.Background(), sendExecution())
		if err != nil || result.OK || !result.Indeterminate {
			t.Fatalf("Execute = %+v, %v", result, err)
		}
		if m.sends != 0 {
			t.Fatalf("sends = %d, want 0", m.sends)
		}
	})
}

type blockingMailer struct {
	fakeMailer
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
	dispatch    atomic.Int32
}

func (m *blockingMailer) Send(ctx context.Context, _ mail.Account, _ mail.Outgoing) (mail.Receipt, error) {
	m.dispatch.Add(1)
	m.startedOnce.Do(func() { close(m.started) })
	select {
	case <-m.release:
		return mail.Receipt{MessageID: "m1", ThreadID: "t1"}, nil
	case <-ctx.Done():
		return mail.Receipt{}, ctx.Err()
	}
}

func TestConcurrentSendClaimsOneDispatcher(t *testing.T) {
	t.Parallel()
	m := &blockingMailer{started: make(chan struct{}), release: make(chan struct{})}
	store := newMemStore()
	ch := &channel{
		mailers: map[string]mailer{ToolkitGmail: m},
		store:   store,
		clock:   fixedClock{now: testNow},
	}

	type executionOutcome struct {
		result shadway.Result
		err    error
	}
	firstDone := make(chan executionOutcome, 1)
	go func() {
		result, err := ch.Execute(context.Background(), sendExecution())
		firstDone <- executionOutcome{result: result, err: err}
	}()
	<-m.started

	secondCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	second, err := ch.Execute(secondCtx, sendExecution())
	if err != nil {
		t.Fatal(err)
	}
	if second.OK || !second.Indeterminate {
		t.Fatalf("concurrent loser = %+v, want indeterminate", second)
	}
	close(m.release)
	if first := <-firstDone; first.err != nil || !first.result.OK {
		t.Fatalf("claim owner = %+v, %v; want success", first.result, first.err)
	}
	if got := m.dispatch.Load(); got != 1 {
		t.Fatalf("backend dispatches = %d, want 1", got)
	}
}

// errIndeterminate mimics a backend transport failure (any non-tool error
// classifies as indeterminate — see internal/composio.IsIndeterminate).
var errIndeterminate = errors.New("connection reset mid-flight")

func TestSendFailureTaxonomy(t *testing.T) {
	t.Parallel()

	t.Run("transport failure is indeterminate and keeps intent", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{sendErr: errIndeterminate}
		store := newMemStore()
		ch := newTestChannel(m, store)

		result, err := ch.Execute(context.Background(), sendExecution())
		if err != nil {
			t.Fatalf("indeterminate outcome must be a Result, got error %v", err)
		}
		if result.OK || result.Err != ErrCodeSendIndeterminate || !result.Indeterminate {
			t.Fatalf("Result = %+v", result)
		}
		if got := store.records[testKey]; got.Status != SendAttempting {
			t.Fatalf("intent record = %+v, want still attempting", got)
		}
	})

	t.Run("definitive rejection is durable across replay", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{sendErr: &composio.ToolError{Slug: "send", Detail: "rejected"}}
		store := newMemStore()
		ch := newTestChannel(m, store)

		first, err := ch.Execute(context.Background(), sendExecution())
		if err != nil || first.OK || first.Err != ErrCodeSendRejected {
			t.Fatalf("first = %+v, %v", first, err)
		}
		m.sendErr = nil
		replayed, err := ch.Execute(context.Background(), sendExecution())
		if err != nil || !reflect.DeepEqual(first, replayed) {
			t.Fatalf("replay = %+v, %v; want %+v", replayed, err, first)
		}
		if m.sends != 1 {
			t.Fatalf("definitively rejected key dispatched %d times", m.sends)
		}
		if got := store.records[testKey]; got.Status != SendRejected {
			t.Fatalf("record = %+v, want rejected", got)
		}
	})

	t.Run("success without durable identity is indeterminate", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{receipt: mail.Receipt{}}
		store := newMemStore()
		ch := newTestChannel(m, store)
		result, err := ch.Execute(context.Background(), sendExecution())
		if err != nil || result.OK || !result.Indeterminate {
			t.Fatalf("result = %+v, %v", result, err)
		}
		if got := store.records[testKey]; got.Status != SendAttempting {
			t.Fatalf("record = %+v, want attempting", got)
		}
	})

	t.Run("store failures are infrastructure errors", func(t *testing.T) {
		t.Parallel()
		store := newMemStore()
		store.failGet = errors.New("db down")
		ch := newTestChannel(&fakeMailer{}, store)
		if _, err := ch.Execute(context.Background(), sendExecution()); err == nil {
			t.Fatal("store failure must propagate as an error")
		}
	})

	t.Run("missing idempotency key refuses", func(t *testing.T) {
		t.Parallel()
		ch := newTestChannel(&fakeMailer{}, newMemStore())
		ex := sendExecution()
		ex.IdempotencyKey = ""
		if _, err := ch.Execute(context.Background(), ex); err == nil {
			t.Fatal("keyless send must refuse")
		}
	})
}

func TestReplyRecordsThreadAtIntent(t *testing.T) {
	t.Parallel()
	m := &fakeMailer{receipt: mail.Receipt{MessageID: "m5", ThreadID: "t5"}}
	store := newMemStore()
	ch := newTestChannel(m, store)

	ex := shadway.Execution{
		Action: shadway.Action{Name: ActionReply, Params: map[string]any{
			"thread_id":       "t5",
			"body":            "accepting",
			"to":              []string{"supplier@x.com"},
			"last_message_id": "m4",
		}},
		Credentials:    shadway.Credentials{Ref: "gmail|usr_1|ca_1"},
		IdempotencyKey: "exec:t-quote-abc:3:0",
	}
	result, err := ch.Execute(context.Background(), ex)
	if err != nil || !result.OK {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
	if m.replies != 1 {
		t.Fatalf("replies = %d", m.replies)
	}
	rec := store.records[ex.IdempotencyKey]
	if rec.ThreadID != "t5" || rec.Action != ActionReply || rec.Subject != "" {
		t.Fatalf("record = %+v", rec)
	}
	if _, hasSubject := result.Output["subject"]; hasSubject {
		t.Fatal("reply output must not fabricate a subject")
	}
}

func TestReadThreadIsStorelessAndNormalized(t *testing.T) {
	t.Parallel()
	m := &fakeMailer{thread: mail.Thread{Messages: []mail.Message{{
		MessageID: "m1", From: "supplier@x.com", To: []string{"me@x.com"},
		Subject: "quote", BodyText: "our price is 3.80",
		SentAt:       time.Date(2026, 8, 12, 9, 0, 0, 0, time.UTC),
		RFCMessageID: "msg-1@mail.x.com",
	}}}}
	store := newMemStore()
	ch := newTestChannel(m, store)

	ex := shadway.Execution{
		Action:      shadway.Action{Name: ActionReadThread, Params: map[string]any{"thread_id": "t1"}},
		Credentials: shadway.Credentials{Ref: "gmail|usr_1|ca_1"},
		// No idempotency key on purpose: reads are naturally replayable.
	}
	result, err := ch.Execute(context.Background(), ex)
	if err != nil || !result.OK {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
	if len(store.records) != 0 {
		t.Fatal("a read must not write send records")
	}
	messages, _ := result.Output["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("Output = %+v", result.Output)
	}
	msg, _ := messages[0].(map[string]any)
	if msg["from"] != "supplier@x.com" || msg["sent_at"] != "2026-08-12T09:00:00Z" {
		t.Fatalf("message = %+v", msg)
	}
	if msg["rfc_message_id"] != "msg-1@mail.x.com" {
		t.Fatalf("read_thread must expose rfc_message_id: %+v", msg)
	}
	if result.Proof != "mailbox://thread/t1" {
		t.Fatalf("Proof = %q", result.Proof)
	}
}

func TestReadThreadOutputIsBounded(t *testing.T) {
	t.Parallel()
	input := make([]mail.Message, maxThreadMessages+5)
	for i := range input {
		input[i] = mail.Message{
			MessageID: fmt.Sprintf("m%03d", i),
			BodyText:  "small",
			SentAt:    testNow.Add(time.Duration(i) * time.Minute),
		}
	}
	input[len(input)-1].BodyText = strings.Repeat("🙂", maxThreadBodyBytes)
	m := &fakeMailer{thread: mail.Thread{Messages: input}}
	ch := newTestChannel(m, newMemStore())
	ex := shadway.Execution{
		Action:      shadway.Action{Name: ActionReadThread, Params: map[string]any{"thread_id": "t1"}},
		Credentials: shadway.Credentials{Ref: "gmail|usr_1|ca_1"},
	}

	result, err := ch.Execute(context.Background(), ex)
	if err != nil || !result.OK {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
	messages, ok := result.Output["messages"].([]any)
	if !ok || len(messages) != maxThreadMessages {
		t.Fatalf("messages = %T/%d, want []any/%d", result.Output["messages"], len(messages), maxThreadMessages)
	}
	if messages[0].(map[string]any)["message_id"] != "m005" {
		t.Fatalf("oldest retained message = %+v, want m005", messages[0])
	}
	body := messages[len(messages)-1].(map[string]any)["body_text"].(string)
	if len(body) > maxThreadBodyBytes || !utf8.ValidString(body) {
		t.Fatalf("bounded body = %d bytes, valid UTF-8=%v", len(body), utf8.ValidString(body))
	}
	if truncated, _ := result.Output["truncated"].(bool); !truncated {
		t.Fatal("bounded read did not disclose truncation")
	}
}

func TestActionsBoundMessageBodies(t *testing.T) {
	t.Parallel()
	for _, action := range []shadway.Action{
		{Name: ActionSend, Params: map[string]any{
			"to": []string{"a@example.com"}, "subject": "subject",
			"body": strings.Repeat("x", maxMessageBodyBytes+1),
		}},
		{Name: ActionReply, Params: map[string]any{
			"thread_id": "t1", "to": []string{"a@example.com"},
			"body": strings.Repeat("x", maxMessageBodyBytes+1),
		}},
	} {
		violations := Actions.Validate(action)
		if len(violations) != 1 || violations[0].Code != shadway.ViolationOutOfRange || violations[0].Key != "body" {
			t.Fatalf("%s violations = %+v", action.Name, violations)
		}
	}
}

func TestExecuteWiringErrors(t *testing.T) {
	t.Parallel()
	ch := newTestChannel(&fakeMailer{}, newMemStore())

	cases := []struct {
		name string
		ex   shadway.Execution
	}{
		{"malformed ref", shadway.Execution{
			Action:      shadway.Action{Name: ActionReadThread},
			Credentials: shadway.Credentials{Ref: "gmail|missing-segment"},
		}},
		{"unknown toolkit", shadway.Execution{
			Action:      shadway.Action{Name: ActionReadThread},
			Credentials: shadway.Credentials{Ref: "fastmail|u|c"},
		}},
		{"unknown action", shadway.Execution{
			Action:      shadway.Action{Name: "mailbox.forward"},
			Credentials: shadway.Credentials{Ref: "gmail|u|c"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ch.Execute(context.Background(), tc.ex); err == nil {
				t.Fatal("wiring bug must surface as a Go error")
			}
		})
	}
}

func TestPackRefRoundTrip(t *testing.T) {
	t.Parallel()
	acct := Account{Toolkit: "gmail", UserID: "usr_1", ConnectionID: "ca_1"}
	got, err := ParseRef(PackRef(acct))
	if err != nil || got != acct {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "gmail", "gmail|u", "gmail|u|c|extra", "|u|c", "gmail||c"} {
		if _, err := ParseRef(bad); err == nil {
			t.Errorf("ParseRef(%q) accepted a malformed ref", bad)
		}
	}
}

func TestSearchReturnsBoundedShortlist(t *testing.T) {
	t.Parallel()
	found := make([]mail.Message, 30)
	for i := range found {
		found[i] = mail.Message{
			MessageID: fmt.Sprintf("m%03d", i), ThreadID: "t1", From: "supplier@x.com",
			Subject: "quote", BodyText: strings.Repeat("x", maxSnippetBytes+50),
			SentAt: testNow.Add(time.Duration(i) * time.Minute),
			Attachments: []mail.Attachment{{
				AttachmentID: "att_1", Filename: "p.pdf", MediaType: "application/pdf", SizeBytes: 10,
			}},
		}
	}
	m := &fakeMailer{found: found}
	ch := newTestChannel(m, newMemStore())
	ex := shadway.Execution{
		Action: shadway.Action{Name: ActionSearch, Params: map[string]any{
			"query": "from:supplier@x.com", "max_results": float64(5),
		}},
		Credentials: shadway.Credentials{Ref: "gmail|usr_1|ca_1"},
	}
	result, err := ch.Execute(context.Background(), ex)
	if err != nil || !result.OK {
		t.Fatalf("Execute = %+v, %v", result, err)
	}
	if m.lastSearch.MaxResults != 5 {
		t.Errorf("mailer received max_results %d, want 5", m.lastSearch.MaxResults)
	}
	messages, _ := result.Output["messages"].([]any)
	if len(messages) != 5 {
		t.Fatalf("returned %d messages, want the 5 the cap allows", len(messages))
	}
	first, _ := messages[0].(map[string]any)
	snippet, _ := first["snippet"].(string)
	if len(snippet) > maxSnippetBytes {
		t.Errorf("snippet is %d bytes, over the %d cap", len(snippet), maxSnippetBytes)
	}
	atts, _ := first["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("attachments = %+v", first["attachments"])
	}
	if truncated, _ := result.Output["truncated"].(bool); !truncated {
		t.Error("a shortlist cut from more hits must disclose truncation")
	}
	// Search hit bodies are untrusted mailbox content.
	if lbl := result.OutputLabels["messages"]; lbl.Integrity != shadway.IntegrityUntrusted {
		t.Errorf("messages label = %+v, want untrusted", lbl)
	}
}

func TestGetAttachmentProducesArtifactAndEnforcesAllowlist(t *testing.T) {
	t.Parallel()
	ex := func(mediaType string) shadway.Execution {
		return shadway.Execution{
			Action: shadway.Action{Name: ActionGetAttachment, Params: map[string]any{
				"message_id": "m1", "attachment_id": "att_1",
			}},
			Credentials: shadway.Credentials{Ref: "gmail|usr_1|ca_1"},
		}
	}

	t.Run("allowed media becomes a pending artifact", func(t *testing.T) {
		m := &fakeMailer{attachment: mail.AttachmentContent{
			Filename: "proposal.pdf", MediaType: "application/pdf", SizeBytes: 3,
			Body: io.NopCloser(strings.NewReader("pdf")),
		}}
		ch := newTestChannel(m, newMemStore())
		result, err := ch.Execute(context.Background(), ex("application/pdf"))
		if err != nil || !result.OK {
			t.Fatalf("Execute = %+v, %v", result, err)
		}
		if len(result.Artifacts) != 1 {
			t.Fatalf("Artifacts = %d, want 1 pending attachment", len(result.Artifacts))
		}
		p := result.Artifacts[0]
		if p.Kind != artifact.KindEmailAttachment || p.MediaType != "application/pdf" || p.Source.ExternalID != "att_1" {
			t.Errorf("pending = %+v", p)
		}
		// The bytes never appear in Output — only metadata does.
		if _, leaked := result.Output["data"]; leaked {
			t.Error("attachment bytes leaked into Output")
		}
		if result.Output["media_type"] != "application/pdf" {
			t.Errorf("Output = %+v", result.Output)
		}
	})

	t.Run("disallowed media is rejected before its bytes matter", func(t *testing.T) {
		m := &fakeMailer{attachment: mail.AttachmentContent{
			Filename: "run.exe", MediaType: "application/x-msdownload",
			Body: io.NopCloser(strings.NewReader("MZ")),
		}}
		ch := newTestChannel(m, newMemStore())
		result, err := ch.Execute(context.Background(), ex("application/x-msdownload"))
		if err != nil {
			t.Fatalf("Execute errored: %v", err)
		}
		if result.OK || result.Err != ErrCodeAttachmentRejected {
			t.Fatalf("result = %+v, want attachment_rejected", result)
		}
		if len(result.Artifacts) != 0 {
			t.Error("a rejected attachment must produce no artifact")
		}
	})

	t.Run("a toolkit that cannot return bytes is rejected", func(t *testing.T) {
		m := &fakeMailer{attachErr: mail.ErrUnsupported}
		ch := newTestChannel(m, newMemStore())
		result, _ := ch.Execute(context.Background(), ex("application/pdf"))
		if result.OK || result.Err != ErrCodeAttachmentRejected {
			t.Fatalf("result = %+v, want attachment_rejected", result)
		}
	})
}
