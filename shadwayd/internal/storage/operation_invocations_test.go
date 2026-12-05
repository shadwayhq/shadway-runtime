package storage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// findInvocation returns the invocation with id from a lease batch, or nil. The
// lease sweep is global across every operation, so a test that shares the database
// asserts on its own row by id rather than on the batch size.
func findInvocation(list []OperationInvocation, id string) *OperationInvocation {
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

// claimInvocation is the per-test helper: it claims one invocation against an
// operation, returning the row and whether this call inserted it.
func claimInvocation(t *testing.T, s *Store, opID, orgID, toolCallID, digest string) (OperationInvocation, bool) {
	t.Helper()
	inv, inserted, err := s.ClaimOperationInvocation(context.Background(), NewInvocation{
		OperationID: opID, OrgID: orgID, Mode: "test", ProviderToolCallID: toolCallID,
		ActionName: "email.search", Params: []byte(`{"query":"x"}`), ParamsDigest: digest,
	})
	if err != nil {
		t.Fatalf("claim invocation: %v", err)
	}
	return inv, inserted
}

// TestInvocationClaimDedup proves the (operation, tool-call) key inserts once: a
// redelivered tool call returns the recorded row, and the reselect keeps the
// ORIGINAL payload digest even when the redelivery carries a different one. That
// preserved digest is what lets the service catch a same-id-different-payload
// integrity failure rather than acting twice.
func TestInvocationClaimDedup(t *testing.T) {
	s := testStore(t)
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)

	first, inserted := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-a")
	if !inserted {
		t.Fatal("first claim did not insert")
	}
	second, inserted := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-b")
	if inserted {
		t.Fatal("redelivery inserted a second invocation")
	}
	if second.ID != first.ID {
		t.Fatalf("redelivery returned a different id: %s vs %s", first.ID, second.ID)
	}
	if second.ParamsDigest != "digest-a" {
		t.Fatalf("reselected digest = %q, want the original digest-a (a redelivery must not overwrite)", second.ParamsDigest)
	}
}

// TestClaimInvocationDelivery proves the write-once delivery claim: the first caller
// wins and gets the row, a second caller wins nothing (no error), so exactly one
// path delivers a settled invocation's result to the live call.
func TestClaimInvocationDelivery(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	inv, _ := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-a")

	now := time.Now().UTC()
	got, claimed, err := s.ClaimInvocationDelivery(ctx, inv.ID, now)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if !claimed {
		t.Fatal("first delivery claim did not win")
	}
	if got.DeliveredAt == nil {
		t.Fatal("won claim did not stamp delivered_at")
	}

	_, claimed, err = s.ClaimInvocationDelivery(ctx, inv.ID, now.Add(time.Second))
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if claimed {
		t.Fatal("second delivery claim won a claim already taken")
	}
}

// TestListTerminalUndeliveredInvocations proves the recovery scan returns a terminal
// invocation whose delivery was never claimed and drops it once claimed, so the
// backstop re-enqueues only what still needs delivering.
func TestListTerminalUndeliveredInvocations(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	inv, _ := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-a")

	now := time.Now().UTC()
	leased, err := s.LeaseOperationInvocations(ctx, "worker-1", now.Add(time.Minute), now, 100)
	if err != nil {
		t.Fatalf("lease: %v", err)
	}
	if findInvocation(leased, inv.ID) == nil {
		t.Fatalf("lease did not claim %s", inv.ID)
	}
	if _, err := s.CompleteOperationInvocation(ctx, InvocationResult{
		ID: inv.ID, LeaseToken: "worker-1", Result: []byte(`{"ok":true}`), At: now,
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}

	undelivered, err := s.ListTerminalUndeliveredInvocations(ctx, 100)
	if err != nil {
		t.Fatalf("list undelivered: %v", err)
	}
	if findInvocation(undelivered, inv.ID) == nil {
		t.Fatalf("terminal undelivered invocation %s not listed", inv.ID)
	}

	if _, _, err := s.ClaimInvocationDelivery(ctx, inv.ID, now); err != nil {
		t.Fatalf("claim delivery: %v", err)
	}
	after, err := s.ListTerminalUndeliveredInvocations(ctx, 100)
	if err != nil {
		t.Fatalf("list after claim: %v", err)
	}
	if findInvocation(after, inv.ID) != nil {
		t.Fatalf("claimed invocation %s still listed as undelivered", inv.ID)
	}
}

// TestInvocationLeaseLifecycle drives one invocation through the durable work
// queue: a lease claims it to running under one owner, a second lease within the
// window claims nothing, and completing it records the result and clears the lease.
func TestInvocationLeaseLifecycle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	inv, _ := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-a")

	now := time.Now()
	leased, err := s.LeaseOperationInvocations(ctx, "worker-1", now.Add(time.Minute), now, 100)
	if err != nil {
		t.Fatalf("lease: %v", err)
	}
	mine := findInvocation(leased, inv.ID)
	if mine == nil {
		t.Fatalf("lease did not claim %s", inv.ID)
	}
	if mine.Status != InvocationRunning || mine.Attempts != 1 || mine.LeaseToken != "worker-1" {
		t.Fatalf("leased invocation = %+v, want running/attempts=1/worker-1", mine)
	}

	// A second sweep inside the lease window must not re-claim this invocation: one
	// execution owner while the first lease holds.
	again, err := s.LeaseOperationInvocations(ctx, "worker-2", now.Add(time.Minute), now, 100)
	if err != nil {
		t.Fatalf("second lease: %v", err)
	}
	if findInvocation(again, inv.ID) != nil {
		t.Fatalf("second lease re-claimed %s while worker-1 held it", inv.ID)
	}

	done, err := s.CompleteOperationInvocation(ctx, InvocationResult{
		ID: inv.ID, LeaseToken: "worker-1", Result: []byte(`{"confirmation":"UA7X29"}`),
		ResultLabels: []byte(`{"integrity":"untrusted"}`), At: now,
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if done.Status != InvocationCompleted || done.LeaseToken != "" || done.FinishedAt == nil {
		t.Fatalf("completed invocation = %+v, want completed/no lease/finished", done)
	}
}

// TestInvocationCompleteRejectsLostLease proves a worker that lost its lease (a
// takeover after its lease lapsed) cannot complete the invocation: the CAS on the
// lease token fails closed.
func TestInvocationCompleteRejectsLostLease(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	inv, _ := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-a")

	now := time.Now()
	if _, err := s.LeaseOperationInvocations(ctx, "worker-1", now.Add(time.Minute), now, 10); err != nil {
		t.Fatalf("lease: %v", err)
	}
	_, err := s.CompleteOperationInvocation(ctx, InvocationResult{
		ID: inv.ID, LeaseToken: "stale-worker", Result: []byte(`{}`), At: now,
	})
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("complete with stale lease err = %v, want ErrLeaseLost", err)
	}
}

// TestInvocationLeaseTakeoverAfterExpiry proves a lapsed lease is reclaimable: once
// the first lease expires, a fresh sweep takes the invocation over and counts a
// second attempt, so a crashed worker never strands the item.
func TestInvocationLeaseTakeoverAfterExpiry(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	inv, _ := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-a")

	start := time.Now()
	if _, err := s.LeaseOperationInvocations(ctx, "worker-1", start.Add(time.Second), start, 10); err != nil {
		t.Fatalf("first lease: %v", err)
	}
	after := start.Add(2 * time.Second) // past the first lease's expiry
	taken, err := s.LeaseOperationInvocations(ctx, "worker-2", after.Add(time.Minute), after, 100)
	if err != nil {
		t.Fatalf("takeover lease: %v", err)
	}
	mine := findInvocation(taken, inv.ID)
	if mine == nil {
		t.Fatalf("takeover did not reclaim expired invocation %s", inv.ID)
	}
	if mine.LeaseToken != "worker-2" || mine.Attempts != 2 {
		t.Fatalf("taken invocation = %+v, want worker-2/attempts=2", mine)
	}
}

// TestInvocationWaitAndResume proves a waiting invocation drops its lease, records
// what it waits on, and returns to the queue on resume so the runner re-leases it.
func TestInvocationWaitAndResume(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	inv, _ := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-a")

	now := time.Now()
	if _, err := s.LeaseOperationInvocations(ctx, "worker-1", now.Add(time.Minute), now, 10); err != nil {
		t.Fatalf("lease: %v", err)
	}
	waiting, err := s.WaitOperationInvocation(ctx, InvocationWait{
		ID: inv.ID, LeaseToken: "worker-1", Phase: InvocationWaitInput, NeedID: "ned_00000000000000000000",
	})
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if waiting.Status != InvocationWaiting || waiting.WaitPhase != InvocationWaitInput ||
		waiting.NeedID != "ned_00000000000000000000" || waiting.LeaseToken != "" {
		t.Fatalf("waiting invocation = %+v, want waiting(input) on the need with no lease", waiting)
	}
	// A waiting invocation is not runnable until resumed.
	if leased, err := s.LeaseOperationInvocations(ctx, "worker-2", now.Add(time.Minute), now, 100); err != nil || findInvocation(leased, inv.ID) != nil {
		t.Fatalf("waiting invocation was leased (err %v); want it left parked", err)
	}
	resumed, err := s.ResumeOperationInvocation(ctx, inv.ID)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if resumed.Status != InvocationQueued {
		t.Fatalf("resumed invocation status = %q, want queued", resumed.Status)
	}
	leased, err := s.LeaseOperationInvocations(ctx, "worker-3", now.Add(time.Minute), now, 100)
	if err != nil || findInvocation(leased, inv.ID) == nil {
		t.Fatalf("re-lease after resume did not claim %s (err %v)", inv.ID, err)
	}
}

// TestRaiseInvocationNeedOnePending proves a non-parking invocation need is created
// without moving the operation, and that a second need on the same operation is
// refused by the one-pending index as ErrNeedPending rather than a raw driver error.
func TestRaiseInvocationNeedOnePending(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)

	need, err := s.RaiseInvocationNeed(ctx, InvocationNeed{
		OperationID: op.ID, Kind: NeedApproval, Question: "approve email.search", ActionDigest: "digest-a",
	})
	if err != nil {
		t.Fatalf("raise first need: %v", err)
	}
	if need.ID == "" || need.Status != NeedPending || need.Kind != NeedApproval {
		t.Fatalf("need = %+v, want a pending approval need", need)
	}
	// The operation is untouched: a non-parking need never changes its status.
	after, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get op: %v", err)
	}
	if after.Status != op.Status {
		t.Fatalf("operation status changed to %q, want unchanged %q", after.Status, op.Status)
	}

	_, err = s.RaiseInvocationNeed(ctx, InvocationNeed{
		OperationID: op.ID, Kind: NeedApproval, Question: "another", ActionDigest: "digest-b",
	})
	if !errors.Is(err, ErrNeedPending) {
		t.Fatalf("second need error = %v, want ErrNeedPending", err)
	}
}

// TestNeedInputTwoPhaseReadConsume proves the two-phase sealed-input access: a read
// leaves the value in place so a failed delivery can retry, and a separate consume
// deletes it once delivery is confirmed.
func TestNeedInputTwoPhaseReadConsume(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	need, err := s.RaiseInvocationNeed(ctx, InvocationNeed{OperationID: op.ID, Kind: NeedInput, Question: "code?"})
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	v := op.StateVersion
	if _, _, err := s.AnswerOperationNeed(ctx, op.ID, OpFence{Version: &v}, AnswerNeed{
		NeedID: need.ID, Approve: true, InputCiphertext: []byte("sealed-value"), At: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("answer: %v", err)
	}

	// A read is non-destructive: two reads both return the value.
	for i := 0; i < 2; i++ {
		gotOrg, gotMode, ct, ok, err := s.ReadOperationNeedInput(ctx, need.ID)
		if err != nil || !ok {
			t.Fatalf("read %d: ok=%v err=%v", i, ok, err)
		}
		if gotOrg != orgID || gotMode != "test" || string(ct) != "sealed-value" {
			t.Fatalf("read %d = %q/%q/%q, want %s/test/sealed-value", i, gotOrg, gotMode, ct, orgID)
		}
	}

	// Consume deletes it; a later read finds nothing.
	if err := s.DeleteOperationNeedInput(ctx, need.ID); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if _, _, _, ok, err := s.ReadOperationNeedInput(ctx, need.ID); ok || err != nil {
		t.Fatalf("read after consume: ok=%v err=%v, want gone", ok, err)
	}
}

// TestNeedLifecycleEmitsEvents proves the outbox learns of a need being raised and
// then resolved, in the same writes that changed them, so the app is pushed both
// times. It installs a minimal projector to avoid depending on the view layer.
func TestNeedLifecycleEmitsEvents(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	s.UseNeedEventProjector(func(need OperationNeed, _ string) (json.RawMessage, error) {
		return json.Marshal(map[string]any{"need": map[string]any{"id": need.ID}})
	})

	need, err := s.RaiseInvocationNeed(ctx, InvocationNeed{OperationID: op.ID, Kind: NeedApproval, ActionDigest: "d"})
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	raised, err := s.ListEvents(ctx, orgID, "test", EventFilter{Types: []string{"operation.need_raised"}}, 10, nil, nil)
	if err != nil {
		t.Fatalf("list raised: %v", err)
	}
	if len(raised) != 1 {
		t.Fatalf("need_raised events = %d, want 1", len(raised))
	}

	v := op.StateVersion
	if _, _, err := s.AnswerOperationNeed(ctx, op.ID, OpFence{Version: &v}, AnswerNeed{
		NeedID: need.ID, Approve: true, At: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	resolved, err := s.ListEvents(ctx, orgID, "test", EventFilter{Types: []string{"operation.need_resolved"}}, 10, nil, nil)
	if err != nil {
		t.Fatalf("list resolved: %v", err)
	}
	if len(resolved) != 1 {
		t.Fatalf("need_resolved events = %d, want 1", len(resolved))
	}
}

// TestGetOperationInvocationByNeed proves an invocation parked on a need can be
// resolved back from the need id, the link the answer and expiry folds follow.
func TestGetOperationInvocationByNeed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	inv, _ := claimInvocation(t, s, op.ID, orgID, "tool_1", "digest-a")

	need, err := s.RaiseInvocationNeed(ctx, InvocationNeed{OperationID: op.ID, Kind: NeedApproval, ActionDigest: "d"})
	if err != nil {
		t.Fatalf("raise need: %v", err)
	}
	now := time.Now()
	if _, err := s.LeaseOperationInvocations(ctx, "worker-1", now.Add(time.Minute), now, 10); err != nil {
		t.Fatalf("lease: %v", err)
	}
	if _, err := s.WaitOperationInvocation(ctx, InvocationWait{
		ID: inv.ID, LeaseToken: "worker-1", Phase: InvocationWaitApproval, NeedID: need.ID,
	}); err != nil {
		t.Fatalf("wait: %v", err)
	}

	got, err := s.GetOperationInvocationByNeed(ctx, need.ID)
	if err != nil {
		t.Fatalf("by need: %v", err)
	}
	if got.ID != inv.ID {
		t.Fatalf("by need returned %s, want %s", got.ID, inv.ID)
	}
	if _, err := s.GetOperationInvocationByNeed(ctx, "ned_does_not_exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing need lookup = %v, want ErrNotFound", err)
	}
}

// TestInvocationOpenListing proves the open-invocation listing and count report an
// operation's unfinished work and exclude terminal rows, which the call-end
// handler and the per-operation cap both read.
func TestInvocationOpenListing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)

	open, _ := claimInvocation(t, s, op.ID, orgID, "tool_open", "d1")
	closed, _ := claimInvocation(t, s, op.ID, orgID, "tool_closed", "d2")
	if _, err := s.FailOperationInvocation(ctx, closed.ID, InvocationDenied, "action_not_granted", time.Now()); err != nil {
		t.Fatalf("deny: %v", err)
	}

	got, err := s.ListOpenOperationInvocations(ctx, op.ID)
	if err != nil {
		t.Fatalf("list open: %v", err)
	}
	if len(got) != 1 || got[0].ID != open.ID {
		t.Fatalf("open invocations = %+v, want only the queued one", got)
	}
	count, err := s.CountOpenOperationInvocations(ctx, op.ID)
	if err != nil {
		t.Fatalf("count open: %v", err)
	}
	if count != 1 {
		t.Fatalf("open count = %d, want 1", count)
	}
}
