package threads

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// narrationModel starts a job on ordinary turns and narrates with say, recording
// every narration request it receives.
type narrationModel struct {
	mu     sync.Mutex
	inputs []NarrationInput
	say    func(context.Context) (string, error)
}

func (m *narrationModel) plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	if len(req.Tools) > 0 {
		return starting(ctx, req)
	}
	var in NarrationInput
	if err := json.Unmarshal([]byte(req.Messages[0].Content), &in); err != nil {
		return modeldriver.Completion{}, err
	}
	m.mu.Lock()
	m.inputs = append(m.inputs, in)
	say := m.say
	m.mu.Unlock()
	text := "Acme will pay on Friday."
	if say != nil {
		var err error
		if text, err = say(ctx); err != nil {
			return modeldriver.Completion{}, err
		}
	}
	return modeldriver.Completion{Text: text, StopReason: modeldriver.StopEndTurn}, nil
}

func (m *narrationModel) calls() []NarrationInput {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]NarrationInput(nil), m.inputs...)
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// appendEvents adds count events of one type after the mandate's current head
// and moves its sequence counter, as the outbox would.
func (f *fixture) appendEvents(mandateID string, count int, eventType, data string) int64 {
	f.t.Helper()
	var head int64
	if err := f.pool.QueryRow(f.ctx, `select next_seq - 1 from mandate_event_seq where mandate_id = $1`, mandateID).Scan(&head); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `
		insert into events (id, org_id, mode, mandate_id, sequence, type, data, occurred_at, dedupe_key)
		select 'evt_' || upper(substr(md5($3 || ':' || g::text), 1, 26)), $1, $2, $3, g, $4, $5::jsonb, now(), 'test:' || g
		from generate_series($6::bigint + 1, $6::bigint + $7::bigint) g`,
		f.p.OrgID, f.p.Mode, mandateID, eventType, data, head, count); err != nil {
		f.t.Fatal(err)
	}
	head += int64(count)
	if _, err := f.pool.Exec(f.ctx, `update mandate_event_seq set next_seq = $2 where mandate_id = $1`, mandateID, head+1); err != nil {
		f.t.Fatal(err)
	}
	return head
}

// dueFor is the narrator's due list narrowed to one thread, so threads other
// tests left in the shared database never interfere.
func (f *fixture) dueFor(threadID string) func(context.Context, int32) ([]storage.DueNarration, error) {
	return func(ctx context.Context, limit int32) ([]storage.DueNarration, error) {
		all, err := f.store.DueThreadNarrations(ctx, 1000)
		if err != nil {
			return nil, err
		}
		for _, d := range all {
			if d.ThreadID == threadID {
				return []storage.DueNarration{d}, nil
			}
		}
		return nil, nil
	}
}

func (f *fixture) due(threadID string) storage.DueNarration {
	f.t.Helper()
	due, err := f.dueFor(threadID)(f.ctx, 1)
	if err != nil || len(due) != 1 {
		f.t.Fatalf("thread %s is not due: %v, %v", threadID, due, err)
	}
	return due[0]
}

const (
	progressEvent  = `{"mandate":{"status":"working","current_state":{"summary":"Still working."}}}`
	completedEvent = `{"mandate":{"status":"completed","current_state":{"summary":"Acme confirmed payment on Friday."}}}`
)

func TestNarrationReadsAPastThousandEventBacklog(t *testing.T) {
	model := &narrationModel{}
	f := newFixture(t, model.plan)
	threadID, mandateID := f.liveThread()
	f.appendEvents(mandateID, 1049, "mandate.progress", progressEvent)
	head := f.appendEvents(mandateID, 1, "mandate.status_changed", completedEvent)

	sub, _, _, _, _ := f.svc.hub.subscribe(threadID, "")
	defer sub.Close()
	if err := f.svc.narrate(f.due(threadID)); err != nil {
		t.Fatal(err)
	}
	calls := model.calls()
	if len(calls) != 1 || calls[0].Status != "completed" || !strings.Contains(strings.Join(calls[0].Changes, " "), "Acme confirmed payment on Friday.") {
		t.Fatalf("narration input = %+v, want the completion at the end of the backlog", calls)
	}
	stored, messages, err := f.store.GetThread(f.ctx, Scope(f.p), threadID)
	if err != nil {
		t.Fatal(err)
	}
	last := messages[len(messages)-1]
	if stored.NarratedSeq != head || last.Kind != "update" || last.Body != "Acme will pay on Friday." || stored.Narrations != 1 {
		t.Fatalf("after narration: seq %d (want %d), last %+v, narrations %d", stored.NarratedSeq, head, last, stored.Narrations)
	}
	if stored.WatchMandateID != nil {
		t.Fatal("watch kept on a finished, fully narrated job")
	}
	select {
	case e := <-sub.Events():
		if added, ok := e.Data.(messageAdded); e.Type != eventMessage || !ok || added.Message.Text != last.Body {
			t.Fatalf("published %s %+v, want the new message", e.Type, e.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("narration was not published to the thread's streams")
	}
}

func TestNarrationWaitsForEventsToSettle(t *testing.T) {
	model := &narrationModel{}
	clock := &fakeClock{now: time.Now()}
	f := newFixture(t, model.plan, func(d *Deps) { d.Now = clock.Now })
	threadID, mandateID := f.liveThread()
	n := newNarrator(f.svc)
	n.due = f.dueFor(threadID)
	pass := func() {
		n.pass()
		n.work.Wait()
	}

	// A steady trickle holds narration back until NarrationMax (3s).
	for range 6 {
		f.appendEvents(mandateID, 1, "mandate.progress", progressEvent)
		pass()
		if len(model.calls()) != 0 {
			t.Fatal("narrated while events were still arriving")
		}
		clock.advance(500 * time.Millisecond)
	}
	f.appendEvents(mandateID, 1, "capability.execution_completed", `{"execution":{"capability":"email.send"}}`)
	pass()
	if got := len(model.calls()); got != 1 {
		t.Fatalf("narrations after the maximum wait = %d, want 1", got)
	}

	// Quiet for NarrationQuiet (600ms) narrates the next burst sooner.
	f.appendEvents(mandateID, 1, "capability.execution_completed", `{"execution":{"capability":"email.send"}}`)
	pass()
	clock.advance(400 * time.Millisecond)
	pass()
	if got := len(model.calls()); got != 1 {
		t.Fatalf("narrated before the burst settled: %d calls", got)
	}
	clock.advance(400 * time.Millisecond)
	pass()
	if got := len(model.calls()); got != 2 {
		t.Fatalf("narrations after a quiet spell = %d, want 2", got)
	}
}

func TestNarratorsRacingForAThreadNarrateOnce(t *testing.T) {
	release := make(chan struct{})
	slow := &narrationModel{say: func(ctx context.Context) (string, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return "Slow narration.", nil
	}}
	f := newFixture(t, slow.plan)
	threadID, mandateID := f.liveThread()
	f.appendEvents(mandateID, 1, "mandate.status_changed", completedEvent)
	d := f.due(threadID)

	// A second process shares the database but not memory.
	fast := &narrationModel{say: func(context.Context) (string, error) { return "Fast narration.", nil }}
	deps := f.svc.deps
	registry := modeldriver.NewRegistry()
	registry.Register("test", planFunc(fast.plan))
	var err error
	if deps.Model, err = NewModel(registry, "test/chat"); err != nil {
		t.Fatal(err)
	}
	other, err := New(deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Stop(context.Background()) })

	slowDone := make(chan error, 1)
	go func() { slowDone <- f.svc.narrate(d) }()
	waitFor(t, func() bool { return len(slow.calls()) == 1 })

	// The lease keeps the second process out while the first holds it.
	if err := other.narrate(d); err != nil {
		t.Fatal(err)
	}
	if len(fast.calls()) != 0 {
		t.Fatal("a second narrator ran under a live lease")
	}
	// Once the lease lapses (the first process stalled), the second takes
	// over, and the first one's late finish is refused by the sequence guard.
	if _, err := f.pool.Exec(f.ctx, `update threads set narration_claimed_until = now() - interval '1 second' where id = $1`, threadID); err != nil {
		t.Fatal(err)
	}
	if err := other.narrate(d); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}
	_, messages, err := f.store.GetThread(f.ctx, Scope(f.p), threadID)
	if err != nil {
		t.Fatal(err)
	}
	var updates []string
	for _, m := range messages {
		if m.Kind == "update" && m.Body != launchMessage {
			updates = append(updates, m.Body)
		}
	}
	if len(updates) != 1 || updates[0] != "Fast narration." {
		t.Fatalf("narrations = %q, want exactly the second process's", updates)
	}
}

func TestNarrationStepsAsideForARunningReply(t *testing.T) {
	model := &narrationModel{}
	f := newFixture(t, model.plan)
	threadID, mandateID := f.liveThread()
	f.appendEvents(mandateID, 1, "mandate.status_changed", completedEvent)
	d := f.due(threadID)
	if _, err := f.pool.Exec(f.ctx,
		`update threads set turn_id = 'msg_running', turn_client_id = 'client-msg-1', turn_owner = 'boot_elsewhere', turn_started_at = now() where id = $1`, threadID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.narrate(d); err != nil {
		t.Fatal(err)
	}
	if len(model.calls()) != 0 {
		t.Fatal("narrated over a running reply")
	}
	if due, _ := f.dueFor(threadID)(f.ctx, 1); len(due) != 0 {
		t.Fatal("a thread with a running reply was listed as due")
	}
}

func TestNarrationPacingDefaults(t *testing.T) {
	l := Limits{}.withDefaults()
	if l.NarrationPoll != 500*time.Millisecond || l.NarrationQuiet != 600*time.Millisecond || l.NarrationMax != 3*time.Second {
		t.Fatalf("narration pacing = tick %v, quiet %v, max %v; want 500ms, 600ms, 3s", l.NarrationPoll, l.NarrationQuiet, l.NarrationMax)
	}
}
