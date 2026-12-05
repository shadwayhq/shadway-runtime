package operation

import (
	"context"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// commitBoundsJSON authorizes commitments on the operation; the guard is still the
// per-commitment authority.
var commitBoundsJSON = []byte(`{"commit":{"may_commit":true}}`)

// fakeCommitDriver is an event driver that records the verdict pushes the answer
// path enqueues, so a test can prove an answered commitment reaches the live call.
type fakeCommitDriver struct {
	mu     sync.Mutex
	pushes []bool
}

func (*fakeCommitDriver) Kind() string { return "phone.call" }
func (*fakeCommitDriver) Mode() Mode   { return ModeEvent }
func (*fakeCommitDriver) Ingest(context.Context, *Mutation, shadway.ExternalEvent) error {
	return nil
}
func (*fakeCommitDriver) Observe(context.Context, *Handle) error                         { return nil }
func (*fakeCommitDriver) OnAuthorityChanged(context.Context, *Mutation, Authority) error { return nil }
func (*fakeCommitDriver) OnCancel(context.Context, *Mutation, string) error              { return nil }
func (*fakeCommitDriver) Execute(context.Context, Command) error                         { return nil }

// OnNeedAnswered enqueues a speak-verdict command the way the phone driver does, so
// answering a commitment need reaches the live call.
func (d *fakeCommitDriver) OnNeedAnswered(ctx context.Context, m *Mutation, need storage.OperationNeed, approved bool) error {
	if need.Kind != storage.NeedCommitment {
		return nil
	}
	d.mu.Lock()
	d.pushes = append(d.pushes, approved)
	d.mu.Unlock()
	seq := 0
	if need.EffectIndex != nil {
		seq = *need.EffectIndex
	}
	return m.EnqueueCommand(ctx, "speak_verdict", seq, []byte(`{}`))
}

// claimCommitOp claims a running event-mode operation carrying commit bounds, the
// state a phone call is in when its agent proposes a commitment.
func claimCommitOp(t *testing.T, s *storage.Store, orgID, mandateID, taskID, key string, bounds []byte) storage.Operation {
	t.Helper()
	ctx := context.Background()
	op, _, err := s.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: key, OrgID: orgID, Mode: "test", TaskID: taskID, MandateID: mandateID,
		Kind: "phone.call", RunMode: "event", MaxSpendMinor: 100_00, MaxOpenPerMandate: 8, Bounds: bounds,
	})
	if err != nil {
		t.Fatalf("claim commit op: %v", err)
	}
	v := op.StateVersion
	running, err := s.AdvanceOperation(ctx, op.ID, storage.OpFence{Version: &v}, storage.OpAdvance{Status: storage.OpRunning})
	if err != nil {
		t.Fatalf("transition running: %v", err)
	}
	return running
}

func commitReq(toolCallID string, effect shadway.ActionEffect, amount int64) CommitRequest {
	return CommitRequest{
		ToolCallID: toolCallID, Kind: "commit", Summary: "agree to the plan",
		AmountMinor: amount, Audience: []string{"counterparty"},
		Spec: shadway.ActionSpec{Name: "phone.call/commit", Effect: effect, SpendBearing: amount > 0, MaterialAmountMinor: 1},
	}
}

// TestCommitAllowAuthorizes proves a reversible commitment under an allowing mandate
// is approved and its effect authorized.
func TestCommitAllowAuthorizes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}), WithEffectGuard(guardFor("phone.call/commit")))
	op := claimCommitOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", commitBoundsJSON)

	v, err := svc.Commit(ctx, op.ID, commitReq("tool-1", shadway.EffectWrite, 0))
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if v.Result != CommitApproved {
		t.Fatalf("result = %q, want approved", v.Result)
	}
	if eff := effectByIndex(t, s, op.ID, 1); eff.Status != storage.EffectAuthorized {
		t.Fatalf("effect status = %q, want authorized", eff.Status)
	}
}

// TestCommitPauseOpensNeed proves an irreversible commitment pauses for approval: it
// returns pending, opens a commitment need, and leaves the call running.
func TestCommitPauseOpensNeed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}), WithEffectGuard(guardFor("phone.call/commit")))
	op := claimCommitOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", commitBoundsJSON)

	v, err := svc.Commit(ctx, op.ID, commitReq("tool-1", shadway.EffectIrreversible, 0))
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if v.Result != CommitPending {
		t.Fatalf("result = %q, want pending", v.Result)
	}
	// The call stays live while the parent decides.
	if got, _ := s.GetOperation(ctx, op.ID); got.Status != storage.OpRunning {
		t.Fatalf("status = %q, want running during a pending commitment", got.Status)
	}
	needs, err := s.ListPendingOperationNeeds(ctx, op.ID)
	if err != nil || len(needs) != 1 || needs[0].Kind != storage.NeedCommitment {
		t.Fatalf("pending needs = %v err=%v, want one commitment need", needs, err)
	}
}

// TestCommitDenyDeclines proves a commitment the mandate does not authorize is
// declined and its effect recorded denied.
func TestCommitDenyDeclines(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}), WithEffectGuard(guardFor("phone.call/other")))
	op := claimCommitOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", commitBoundsJSON)

	v, err := svc.Commit(ctx, op.ID, commitReq("tool-1", shadway.EffectWrite, 0))
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if v.Result != CommitDeclined {
		t.Fatalf("result = %q, want declined", v.Result)
	}
	if eff := effectByIndex(t, s, op.ID, 1); eff.Status != storage.EffectDenied {
		t.Fatalf("effect status = %q, want denied", eff.Status)
	}
}

// TestCommitBoundsDeclineRecordsNothing proves an operation whose bounds forbid
// commitments declines without gating, recording no effect.
func TestCommitBoundsDeclineRecordsNothing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}), WithEffectGuard(guardFor("phone.call/commit")))
	op := claimCommitOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", []byte(`{"commit":{"may_commit":false}}`))

	v, err := svc.Commit(ctx, op.ID, commitReq("tool-1", shadway.EffectWrite, 0))
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if v.Result != CommitDeclined {
		t.Fatalf("result = %q, want declined", v.Result)
	}
	if _, err := s.GetOperationEffect(ctx, op.ID, 1); err == nil {
		t.Fatalf("an effect was recorded, want none when bounds forbid commitments")
	}
}

// TestCommitIdempotentOnToolCall proves a redelivered function call returns the same
// verdict and records only one effect.
func TestCommitIdempotentOnToolCall(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}), WithEffectGuard(guardFor("phone.call/commit")))
	op := claimCommitOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", commitBoundsJSON)

	first, err := svc.Commit(ctx, op.ID, commitReq("tool-1", shadway.EffectWrite, 0))
	if err != nil {
		t.Fatalf("commit 1: %v", err)
	}
	second, err := svc.Commit(ctx, op.ID, commitReq("tool-1", shadway.EffectWrite, 0))
	if err != nil {
		t.Fatalf("commit 2: %v", err)
	}
	if first.Result != second.Result {
		t.Fatalf("redelivery result = %q, want same as first %q", second.Result, first.Result)
	}
	if _, err := s.GetOperationEffect(ctx, op.ID, 2); err == nil {
		t.Fatalf("a second effect was recorded, want the redelivery deduped")
	}
}

// TestCommitPendingAnswerPushesVerdict proves answering a pending commitment enqueues
// the verdict push the phone driver speaks on the live call.
func TestCommitPendingAnswerPushesVerdict(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	driver := &fakeCommitDriver{}
	svc := NewService(s, WithClock(realClock{}), WithEffectGuard(guardFor("phone.call/commit")), WithEventDrivers(driver))
	op := claimCommitOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", commitBoundsJSON)

	if _, err := svc.Commit(ctx, op.ID, commitReq("tool-1", shadway.EffectIrreversible, 0)); err != nil {
		t.Fatalf("commit: %v", err)
	}
	need := onlyPendingNeed(t, s, op.ID)
	if err := svc.AnswerNeed(ctx, need.ID, NeedAnswer{Approve: true, ActionDigest: need.ActionDigest}); err != nil {
		t.Fatalf("answer: %v", err)
	}

	driver.mu.Lock()
	pushes := append([]bool(nil), driver.pushes...)
	driver.mu.Unlock()
	if len(pushes) != 1 || !pushes[0] {
		t.Fatalf("pushes = %v, want exactly one approval push", pushes)
	}
	if got := pendingCommandsFor(t, s, op.ID, "speak_verdict"); len(got) != 1 {
		t.Fatalf("pending speak_verdict commands = %d, want 1", len(got))
	}
}
