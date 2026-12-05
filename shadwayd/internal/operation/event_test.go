package operation

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakePhoneDriver is a minimal event driver standing in for phone: it folds
// provider webhooks into state (Ingest), reconciles a missed webhook (Observe),
// and enqueues stop and authority-push commands the runner later executes. It
// records what it executed so a test can prove a provider call happened exactly
// where expected and never inside a mutation.
type fakePhoneDriver struct {
	clock shadway.Clock

	mu       sync.Mutex
	executed []Command
	observed int
	failNext bool
}

func (*fakePhoneDriver) Kind() string { return "phone.call" }
func (*fakePhoneDriver) Mode() Mode   { return ModeEvent }

func (d *fakePhoneDriver) Ingest(ctx context.Context, m *Mutation, ev shadway.ExternalEvent) error {
	// A late webhook for a finished call must not re-open or re-settle it.
	if storage.OperationTerminal(m.Op().Status) {
		return nil
	}
	src := ev.ProviderEventID
	switch ev.Kind {
	case "call_started":
		return m.Transition(ctx, storage.OpRunning, "connected",
			storage.OpEventWrite{Kind: "operation.progress", SourceID: src})
	case "transcript_updated":
		return m.Progress(ctx, "a turn happened",
			storage.OpEventWrite{Kind: "operation.progress", SourceID: src})
	case "call_ended":
		// The analysis webhook should follow; schedule a reconciliation poll as the
		// backstop if it never lands.
		if err := m.Transition(ctx, storage.OpRunning, "ended",
			storage.OpEventWrite{Kind: "operation.progress", SourceID: src}); err != nil {
			return err
		}
		return m.ScheduleNextPoll(ctx, d.clock.Now().Add(2*time.Minute))
	case "call_analyzed":
		if err := m.RecordFacts(ctx, []string{"summary (untrusted): resolved"}); err != nil {
			return err
		}
		return m.Settle(ctx, storage.OpCompleted, "", "call complete", nil)
	}
	return nil
}

func (d *fakePhoneDriver) Observe(ctx context.Context, h *Handle) error {
	d.mu.Lock()
	d.observed++
	d.mu.Unlock()
	// Reconciliation stands in for a GetCall that found the call ended with an
	// analysis available: settle rather than schedule another poll.
	return h.Settle(ctx, storage.OpCompleted, "", "reconciled after missed webhook", nil)
}

func (d *fakePhoneDriver) OnAuthorityChanged(ctx context.Context, m *Mutation, auth Authority) error {
	if err := m.EnqueueCommand(ctx, "update_authority", auth.Version, []byte(`{}`)); err != nil {
		return err
	}
	return m.SupersedeCommands(ctx, "update_authority", auth.Version)
}

func (d *fakePhoneDriver) OnCancel(ctx context.Context, m *Mutation, reason string) error {
	return m.EnqueueCommand(ctx, "stop_call", 0, []byte(`{"reason":"`+reason+`"}`))
}

func (d *fakePhoneDriver) Execute(ctx context.Context, cmd Command) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failNext {
		d.failNext = false
		return errors.New("provider timeout")
	}
	d.executed = append(d.executed, cmd)
	return nil
}

// claimEventOp claims one event-mode operation for a test and returns it.
func claimEventOp(t *testing.T, s *storage.Store, orgID, mandateID, taskID, key string) storage.Operation {
	t.Helper()
	op, _, err := s.ClaimOperation(context.Background(), storage.NewOperation{
		ExecutionKey: key, OrgID: orgID, Mode: "test", TaskID: taskID, MandateID: mandateID,
		Kind: "phone.call", RunMode: "event", MaxSpendMinor: 100_00, MaxOpenPerMandate: 8,
	})
	if err != nil {
		t.Fatalf("claim event op: %v", err)
	}
	return op
}

// undeliveredWakesFor counts an operation's routed-but-undelivered parent wakes,
// filtered to this operation so a shared test database's other rows do not bleed
// into the count.
func undeliveredWakesFor(t *testing.T, s *storage.Store, opID string) int {
	t.Helper()
	wakes, err := s.ListUndeliveredWakes(context.Background(), 256)
	if err != nil {
		t.Fatalf("list undelivered wakes: %v", err)
	}
	n := 0
	for _, w := range wakes {
		if w.OperationID == opID {
			n++
		}
	}
	return n
}

// pendingCommandsFor returns an operation's pending commands of a kind,
// claiming them to read them (the claim only bumps attempts; status stays
// pending).
func pendingCommandsFor(t *testing.T, s *storage.Store, opID, kind string) []storage.OperationCommand {
	t.Helper()
	var out []storage.OperationCommand
	for _, c := range claimCommandsOf(t, opID) {
		if c.Kind == kind {
			out = append(out, c)
		}
	}
	return out
}

// claimCommandsOf claims one operation's pending commands the way the
// sender's batch claim does. The batch claim takes the oldest pending
// commands across the whole shared test database, so leftovers from other
// tests could crowd out the ones a test just made.
func claimCommandsOf(t *testing.T, opID string) []storage.OperationCommand {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv(storageEnvDatabaseURL))
	if err != nil {
		t.Fatalf("claim connect: %v", err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `update operation_commands set attempts = attempts + 1, updated_at = now()
	where operation_id = $1 and status = 'pending'
	returning id, operation_id, kind, payload, status, attempts, last_error`, opID)
	if err != nil {
		t.Fatalf("claim commands of %s: %v", opID, err)
	}
	var out []storage.OperationCommand
	for rows.Next() {
		var c storage.OperationCommand
		if err := rows.Scan(&c.ID, &c.OperationID, &c.Kind, &c.Payload, &c.Status, &c.Attempts, &c.LastError); err != nil {
			t.Fatalf("scan command: %v", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("claim commands of %s: %v", opID, err)
	}
	return out
}

// TestIngestLifecycleSettlesAndWakesOnce proves the webhook path drives an
// event-mode operation start → progress → end → analyzed, settles it once, and
// that a redelivered terminal webhook does not raise a second parent wake.
func TestIngestLifecycleSettlesAndWakesOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	driver := &fakePhoneDriver{clock: realClock{}}
	svc := NewService(s, WithClock(realClock{}), WithEventDrivers(driver))

	op := claimEventOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")

	steps := []struct{ kind, id string }{
		{"call_started", "c1:call_started"},
		{"transcript_updated", "c1:transcript:1"},
		{"transcript_updated", "c1:transcript:2"},
		{"call_ended", "c1:call_ended"},
		{"call_analyzed", "c1:call_analyzed"},
	}
	for _, st := range steps {
		ev := shadway.ExternalEvent{Provider: "retell", ProviderEventID: st.id, Capability: "phone", Kind: st.kind}
		if err := svc.Ingest(ctx, op.ID, ev); err != nil {
			t.Fatalf("ingest %s: %v", st.kind, err)
		}
	}

	final, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if final.Status != storage.OpCompleted {
		t.Fatalf("status = %q, want completed", final.Status)
	}
	if len(final.Facts) == 0 {
		t.Fatalf("facts empty, want the analysis summary recorded")
	}
	if got := undeliveredWakesFor(t, s, op.ID); got != 1 {
		t.Fatalf("undelivered wakes = %d, want exactly 1 terminal wake", got)
	}

	// A redelivered analysis webhook after settle must be a no-op: no second wake.
	dup := shadway.ExternalEvent{Provider: "retell", ProviderEventID: "c1:call_analyzed", Capability: "phone", Kind: "call_analyzed"}
	if err := svc.Ingest(ctx, op.ID, dup); err != nil {
		t.Fatalf("ingest duplicate analyzed: %v", err)
	}
	if got := undeliveredWakesFor(t, s, op.ID); got != 1 {
		t.Fatalf("undelivered wakes after redelivery = %d, want still 1", got)
	}
}

// TestObserveSettlesMissedWebhook proves the poll path reconciles an operation
// whose analysis webhook never arrived: leased because its next poll is due, its
// driver's Observe settles it.
func TestObserveSettlesMissedWebhook(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	driver := &fakePhoneDriver{clock: realClock{}}
	svc := NewService(s, WithClock(realClock{}), WithEventDrivers(driver))

	op := claimEventOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")

	// Start and end the call through webhooks, which schedules the backstop poll.
	for _, st := range []struct{ kind, id string }{{"call_started", "c1:call_started"}, {"call_ended", "c1:call_ended"}} {
		ev := shadway.ExternalEvent{Provider: "retell", ProviderEventID: st.id, Capability: "phone", Kind: st.kind}
		if err := svc.Ingest(ctx, op.ID, ev); err != nil {
			t.Fatalf("ingest %s: %v", st.kind, err)
		}
	}

	// The analysis never lands. Time passes; the poll comes due and the runner
	// leases the operation for reconciliation.
	now := time.Now().UTC().Add(5 * time.Minute)
	leased, err := s.LeasePollableOperations(ctx, "poll-token", now.Add(time.Minute), now, 10)
	if err != nil {
		t.Fatalf("lease pollable: %v", err)
	}
	h := handleFor(s, realClock{}, "poll-token", findOp(t, leased, op.ID))
	if err := driver.Observe(ctx, h); err != nil {
		t.Fatalf("observe: %v", err)
	}

	final, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if final.Status != storage.OpCompleted {
		t.Fatalf("status = %q, want completed after reconciliation", final.Status)
	}
	if driver.observed != 1 {
		t.Fatalf("observed = %d, want exactly 1 reconciliation read", driver.observed)
	}
}

// TestCancelEnqueuesStopCommand proves a cancel enqueues the driver's stop
// command through the outbox and that executing it calls the provider exactly
// once, never inside the mutation.
func TestCancelEnqueuesStopCommand(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	driver := &fakePhoneDriver{clock: realClock{}}
	svc := NewService(s, WithClock(realClock{}), WithEventDrivers(driver))

	op := claimEventOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	started := shadway.ExternalEvent{Provider: "retell", ProviderEventID: "c1:call_started", Capability: "phone", Kind: "call_started"}
	if err := svc.Ingest(ctx, op.ID, started); err != nil {
		t.Fatalf("ingest started: %v", err)
	}

	if _, err := svc.Cancel(ctx, op.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	pending := pendingCommandsFor(t, s, op.ID, "stop_call")
	if len(pending) != 1 {
		t.Fatalf("pending stop_call commands = %d, want 1", len(pending))
	}

	// The runner's command sweep executes the command outside any transaction.
	cmd := pending[0]
	if err := driver.Execute(ctx, Command{ID: cmd.ID, OperationID: cmd.OperationID, Kind: cmd.Kind, Payload: cmd.Payload}); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if err := s.MarkOperationCommandSent(ctx, cmd.ID); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if len(driver.executed) != 1 || driver.executed[0].Kind != "stop_call" {
		t.Fatalf("executed = %+v, want exactly one stop_call", driver.executed)
	}
}

// TestAuthorityChangeSupersedesStalePush proves a fresh authority push enqueues a
// new command and retires the older pending one, so only the newest reaches the
// provider.
func TestAuthorityChangeSupersedesStalePush(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	driver := &fakePhoneDriver{clock: realClock{}}
	svc := NewService(s, WithClock(realClock{}), WithEventDrivers(driver))

	op := claimEventOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	started := shadway.ExternalEvent{Provider: "retell", ProviderEventID: "c1:call_started", Capability: "phone", Kind: "call_started"}
	if err := svc.Ingest(ctx, op.ID, started); err != nil {
		t.Fatalf("ingest started: %v", err)
	}

	if err := svc.AuthorityChanged(ctx, mandateID, Authority{Version: 2, MaxSpendMinor: 90_00}); err != nil {
		t.Fatalf("authority v2: %v", err)
	}
	if err := svc.AuthorityChanged(ctx, mandateID, Authority{Version: 3, MaxSpendMinor: 80_00}); err != nil {
		t.Fatalf("authority v3: %v", err)
	}

	pending := pendingCommandsFor(t, s, op.ID, "update_authority")
	if len(pending) != 1 {
		t.Fatalf("pending update_authority commands = %d, want 1 (the stale push superseded)", len(pending))
	}
	if want := commandID(op.ID, "update_authority", 3); pending[0].ID != want {
		t.Fatalf("pending command id = %q, want the newest %q", pending[0].ID, want)
	}
}

// TestCommandRetryCapFailsForGood proves a command that keeps failing stays
// pending until its attempt cap, then is failed for good so it cannot spin.
func TestCommandRetryCapFailsForGood(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimEventOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")

	id := commandID(op.ID, "stop_call", 0)
	if _, inserted, err := s.EnqueueOperationCommand(ctx, id, op.ID, "stop_call", []byte(`{}`)); err != nil || !inserted {
		t.Fatalf("enqueue: inserted=%v err=%v", inserted, err)
	}

	// First failure under a cap of 2: attempts becomes 1, so it stays pending.
	claimCommandsOf(t, op.ID)
	if err := s.MarkOperationCommandFailed(ctx, id, 2, "boom"); err != nil {
		t.Fatalf("mark failed 1: %v", err)
	}
	if got := pendingCommandsFor(t, s, op.ID, "stop_call"); len(got) != 1 {
		t.Fatalf("after first failure pending = %d, want 1 (still retryable)", len(got))
	}

	// Second failure reaches the cap: it is failed for good and no longer pending.
	claimCommandsOf(t, op.ID)
	if err := s.MarkOperationCommandFailed(ctx, id, 2, "boom"); err != nil {
		t.Fatalf("mark failed 2: %v", err)
	}
	if got := pendingCommandsFor(t, s, op.ID, "stop_call"); len(got) != 0 {
		t.Fatalf("after cap pending = %d, want 0 (failed for good)", len(got))
	}
}
