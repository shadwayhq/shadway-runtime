package notify

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// memDeliveries is an in-memory outbox that hands out each queued delivery
// once and records how it was settled.
type memDeliveries struct {
	mu       sync.Mutex
	queue    []storage.NotificationDelivery
	settled  map[string]storage.NotificationOutcome
	leaseFor map[string]string
}

func newMemDeliveries(ds ...storage.NotificationDelivery) *memDeliveries {
	return &memDeliveries{queue: ds, settled: make(map[string]storage.NotificationOutcome), leaseFor: make(map[string]string)}
}

func (m *memDeliveries) ClaimNotificationDelivery(_ context.Context, token string, _, _ time.Time) (storage.NotificationDelivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.queue) == 0 {
		return storage.NotificationDelivery{}, storage.ErrNotFound
	}
	d := m.queue[0]
	m.queue = m.queue[1:]
	m.leaseFor[d.ID] = token
	return d, nil
}

func (m *memDeliveries) SettleNotificationDelivery(_ context.Context, id, token string, outcome storage.NotificationOutcome, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaseFor[id] != token {
		return storage.ErrNotFound
	}
	m.settled[id] = outcome
	return nil
}

// fakeMembers treats everyone as a member unless listed in former; err fails
// every check.
type fakeMembers struct {
	former map[string]bool
	err    error
}

func (f fakeMembers) IsMember(_ context.Context, _, userID string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return !f.former[userID], nil
}

type fakeSender struct {
	mu   sync.Mutex
	err  error
	sent []Message
}

func (s *fakeSender) Send(_ context.Context, m Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.sent = append(s.sent, m)
	return nil
}

// fakeEmails answers from a map; a user in errs fails the lookup.
type fakeEmails struct {
	byUser map[string]string
	errs   map[string]error
}

func (f fakeEmails) Email(_ context.Context, userID string) (string, error) {
	if err := f.errs[userID]; err != nil {
		return "", err
	}
	if email, ok := f.byUser[userID]; ok {
		return email, nil
	}
	return "", ErrNoEmail
}

var testNow = time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func taskDelivery(attempts int) storage.NotificationDelivery {
	return storage.NotificationDelivery{
		ID: "ntf_1", OrgName: "Acme", EventID: "evt_1", UserID: "user_ada", Kind: storage.NotificationTaskFailed,
		Attempts: attempts, MandateID: "mnd_1", Objective: "Reconcile invoices",
		EventData: []byte(`{"mandate":{"current_state":{"summary":"Stopped: bank login failed."}}}`),
	}
}

func TestDispatcherOutcomes(t *testing.T) {
	approval := storage.NotificationDelivery{
		ID: "ntf_1", OrgName: "Acme", EventID: "evt_1", UserID: "user_ada", Kind: storage.NotificationApproval,
		Attempts: 1, MandateID: "mnd_1", EventData: []byte(`{"approval":{"id":"apr_1","question":"Pay?","action":{"capability":"pay","consequence":"Pays"}}}`),
	}
	resolved := approval
	resolved.ApprovalStatus = "approved"
	pending := approval
	pending.ApprovalStatus = "pending"
	lookupDown := errors.New("identity provider unavailable")

	cases := []struct {
		name       string
		delivery   storage.NotificationDelivery
		sendErr    error
		lookupErr  error
		noEmail    bool
		members    fakeMembers
		wantStatus string
		wantRetry  bool
		wantSent   bool
	}{
		{name: "sent", delivery: taskDelivery(1), wantStatus: storage.NotificationSent, wantSent: true},
		{name: "pending approval sent", delivery: pending, wantStatus: storage.NotificationSent, wantSent: true},
		{name: "resolved approval skipped", delivery: resolved, wantStatus: storage.NotificationSkipped},
		{name: "no verified email skipped", delivery: taskDelivery(1), noEmail: true, wantStatus: storage.NotificationSkipped},
		{name: "lookup failure retried", delivery: taskDelivery(1), lookupErr: lookupDown, wantStatus: storage.NotificationPending, wantRetry: true},
		{name: "former member skipped", delivery: pending, members: fakeMembers{former: map[string]bool{"user_ada": true}}, wantStatus: storage.NotificationSkipped},
		{name: "membership check failure retried", delivery: pending, members: fakeMembers{err: lookupDown}, wantStatus: storage.NotificationPending, wantRetry: true},
		{name: "transient send failure retried", delivery: taskDelivery(2), sendErr: &SendError{Status: 503}, wantStatus: storage.NotificationPending, wantRetry: true},
		{name: "throttled send retried", delivery: taskDelivery(1), sendErr: &SendError{Status: 429}, wantStatus: storage.NotificationPending, wantRetry: true},
		{name: "rejected send fails", delivery: taskDelivery(1), sendErr: &SendError{Status: 422}, wantStatus: storage.NotificationFailed},
		{name: "last attempt gives up", delivery: taskDelivery(maxAttempts), sendErr: &SendError{Status: 503}, wantStatus: storage.NotificationFailed},
		{name: "reclaimed past the limit gives up", delivery: taskDelivery(maxAttempts + 1), wantStatus: storage.NotificationFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemDeliveries(tc.delivery)
			sender := &fakeSender{err: tc.sendErr}
			emails := fakeEmails{byUser: map[string]string{"user_ada": "ada@example.com"}, errs: map[string]error{"user_ada": tc.lookupErr}}
			if tc.noEmail {
				emails.byUser = nil
			}
			d := NewDispatcher(DispatcherConfig{
				Store: store, Sender: sender, Emails: emails, Members: tc.members, AppBaseURL: "https://app.example.com",
				Clock: fixedClock{testNow}, Logger: discardLogger(),
			})
			d.drain(context.Background())

			got, ok := store.settled[tc.delivery.ID]
			if !ok {
				t.Fatal("delivery was not settled")
			}
			if got.Status != tc.wantStatus {
				t.Fatalf("status = %s (%s), want %s", got.Status, got.Detail, tc.wantStatus)
			}
			if (got.NextAttemptAt != nil) != tc.wantRetry {
				t.Fatalf("next attempt = %v, want retry %v", got.NextAttemptAt, tc.wantRetry)
			}
			if tc.wantRetry && !got.NextAttemptAt.After(testNow) {
				t.Fatalf("retry at %v is not after now", got.NextAttemptAt)
			}
			if (len(sender.sent) == 1) != tc.wantSent {
				t.Fatalf("sent %d emails, want sent %v", len(sender.sent), tc.wantSent)
			}
			if tc.wantSent {
				m := sender.sent[0]
				if m.To != "ada@example.com" || m.IdempotencyKey != "notify:evt_1:user_ada" {
					t.Fatalf("message to %q key %q", m.To, m.IdempotencyKey)
				}
			}
		})
	}
}

func TestDispatcherBacksOffExponentially(t *testing.T) {
	d := NewDispatcher(DispatcherConfig{Clock: fixedClock{testNow}})
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{attempts: 1, want: 30 * time.Second},
		{attempts: 2, want: time.Minute},
		{attempts: 4, want: 4 * time.Minute},
		{attempts: 7, want: maxBackoff},
	}
	for _, tc := range cases {
		outcome := d.retry(taskDelivery(tc.attempts), errors.New("down"))
		if got := outcome.NextAttemptAt.Sub(testNow); got != tc.want {
			t.Errorf("attempt %d backoff = %v, want %v", tc.attempts, got, tc.want)
		}
	}
}

func TestDispatcherWithoutEmailSkips(t *testing.T) {
	store := newMemDeliveries(taskDelivery(1))
	d := NewDispatcher(DispatcherConfig{Store: store, Clock: fixedClock{testNow}, Logger: discardLogger()})
	d.drain(context.Background())
	if got := store.settled["ntf_1"]; got.Status != storage.NotificationSkipped {
		t.Fatalf("status = %s, want skipped", got.Status)
	}
}

func TestDispatcherStartStop(t *testing.T) {
	store := newMemDeliveries(taskDelivery(1))
	sender := &fakeSender{}
	d := NewDispatcher(DispatcherConfig{
		Store: store, Sender: sender, Emails: fakeEmails{byUser: map[string]string{"user_ada": "ada@example.com"}},
		Members: fakeMembers{}, AppBaseURL: "https://app.example.com", Clock: fixedClock{testNow}, Logger: discardLogger(),
	})
	d.Start()
	deadline := time.Now().Add(5 * time.Second)
	for {
		store.mu.Lock()
		_, done := store.settled["ntf_1"]
		store.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dispatcher did not deliver within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	d.Stop()
	if len(sender.sent) != 1 {
		t.Fatalf("sent %d, want 1", len(sender.sent))
	}
}

func TestRenderInboundMessage(t *testing.T) {
	d := NewDispatcher(DispatcherConfig{AppBaseURL: "https://app.example.com", Clock: fixedClock{testNow}})
	delivery := storage.NotificationDelivery{
		Kind: storage.NotificationInboundMessage, OrgName: "Acme",
		Attention: &storage.AttentionNotice{
			ItemID: "att_1", Status: "open", MessageCount: 2,
			ContactAddress: "+14155552671", WorkspaceAddress: "+14155550199",
			MessageBody: "my card number is 4111",
		},
	}
	msg, skip, err := d.render(context.Background(), delivery, "")
	if err != nil || skip != "" {
		t.Fatalf("skip=%q err=%v", skip, err)
	}
	if !strings.Contains(msg.Text, "2671") || strings.Contains(msg.Text, "+14155552671") || strings.Contains(msg.Text, "card number") {
		t.Errorf("email must show only the number's tail and no message text:\n%s", msg.Text)
	}
	if !strings.Contains(msg.Text, "/needs-you") {
		t.Errorf("email does not link to Needs you:\n%s", msg.Text)
	}

	delivery.Attention.Status = "resolved"
	if _, skip, _ := d.render(context.Background(), delivery, ""); skip == "" {
		t.Error("an item someone resolved was still emailed")
	}
}
