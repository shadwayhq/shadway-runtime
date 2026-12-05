package operation

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// claimLoopOp claims a loop-mode operation the runner can lease for driving, with
// enough spend headroom that a small guarded effect reserves without hitting the cap.
func claimLoopOp(t *testing.T, s *storage.Store, orgID, mandateID, taskID, key string) storage.Operation {
	t.Helper()
	op, _, err := s.ClaimOperation(context.Background(), storage.NewOperation{
		ExecutionKey: key, OrgID: orgID, Mode: "test", TaskID: taskID, MandateID: mandateID,
		Kind: "phone.call", RunMode: "loop", MaxSpendMinor: 100_00, MaxOpenPerMandate: 8,
	})
	if err != nil {
		t.Fatalf("claim loop op: %v", err)
	}
	return op
}

// leaseGuardedHandle leases a claimed operation and builds a Handle wired with the
// effect guard, the way the runner does before driving.
func leaseGuardedHandle(t *testing.T, s *storage.Store, g *Guard, opID string) *Handle {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	// The shared test database holds other tests' queued work; lease enough to
	// be sure this test's operation is in the batch.
	leased, err := s.LeaseOperations(ctx, "loop-token", now.Add(time.Minute), now, 0, 10_000)
	if err != nil {
		t.Fatalf("lease operations: %v", err)
	}
	h := &Handle{store: s, effectGuard: g, clock: realClock{}, token: "loop-token", op: findOp(t, leased, opID)}
	// A real driver moves the operation to running before its first effect; a need
	// is only ever opened from running.
	if err := h.Transition(ctx, storage.OpRunning, "connected"); err != nil {
		t.Fatalf("transition running: %v", err)
	}
	return h
}

func guardFor(actions ...string) *Guard {
	return NewGuard(fakeAuthorizer{mandate: allowingMandate(actions...)}, realClock{})
}

// criticalProposal is an irreversible external effect, which the guard pauses on for
// a human decision.
func criticalProposal() EffectProposal {
	return EffectProposal{
		Kind: "enroll", Reason: "confirm enrollment in the plan",
		Audience: []string{"+15551230000"},
		Spec:     shadway.ActionSpec{Name: "phone.call/enroll", Effect: shadway.EffectIrreversible},
	}
}

// TestProposeEffectAllowsAuthorizes proves a low-consequence effect under an
// allowing mandate is claimed authorized, ready for the driver to dispatch.
func TestProposeEffectAllowsAuthorizes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/say"), op.ID)

	eff, dec, err := h.ProposeEffect(ctx, EffectProposal{
		Kind: "say", Spec: shadway.ActionSpec{Name: "phone.call/say", Effect: shadway.EffectWrite},
	})
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if dec.Verdict != shadway.Allow {
		t.Fatalf("verdict = %s, want allow", dec.Verdict)
	}
	if eff.Status != storage.EffectAuthorized {
		t.Fatalf("effect status = %q, want authorized", eff.Status)
	}
}

// TestProposeEffectPauseOpensNeedThenApproveAuthorizes proves the full gate: a
// critical effect pauses the operation on an approval need, and answering it with
// the matching digest authorizes the effect and returns the operation to running.
func TestProposeEffectPauseOpensNeedThenApproveAuthorizes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}))
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/enroll"), op.ID)

	eff, dec, err := h.ProposeEffect(ctx, criticalProposal())
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if dec.Verdict != shadway.Pause {
		t.Fatalf("verdict = %s, want pause", dec.Verdict)
	}

	parked, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get parked: %v", err)
	}
	if parked.Status != storage.OpWaitingApproval {
		t.Fatalf("status = %q, want waiting_approval", parked.Status)
	}
	needs, err := s.ListPendingOperationNeeds(ctx, op.ID)
	if err != nil || len(needs) != 1 {
		t.Fatalf("pending needs = %d err=%v, want exactly 1", len(needs), err)
	}
	need := needs[0]
	if need.EffectIndex == nil || *need.EffectIndex != eff.EffectIndex {
		t.Fatalf("need effect index = %v, want %d", need.EffectIndex, eff.EffectIndex)
	}

	if err := svc.AnswerNeed(ctx, need.ID, NeedAnswer{Approve: true, ActionDigest: need.ActionDigest}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	resumed, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get resumed: %v", err)
	}
	if resumed.Status != storage.OpRunning {
		t.Fatalf("status = %q, want running after approval", resumed.Status)
	}
	settled := effectByIndex(t, s, op.ID, eff.EffectIndex)
	if settled.Status != storage.EffectAuthorized {
		t.Fatalf("effect status = %q, want authorized after approval", settled.Status)
	}
}

// TestAnswerNeedDenyReleasesReservation proves a denial moves the gated effect to
// denied and releases the reservation it held, so an oversubscribed mandate recovers
// the spend the effect will never use.
func TestAnswerNeedDenyReleasesReservation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}))
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/enroll"), op.ID)

	p := criticalProposal()
	p.AmountMinor = 5_00
	eff, _, err := h.ProposeEffect(ctx, p)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if usage, _ := s.GetMandateUsage(ctx, mandateID); usage.ReservedMinor != 5_00 {
		t.Fatalf("reserved after claim = %d, want 500", usage.ReservedMinor)
	}

	need := onlyPendingNeed(t, s, op.ID)
	if err := svc.AnswerNeed(ctx, need.ID, NeedAnswer{Approve: false, ActionDigest: need.ActionDigest}); err != nil {
		t.Fatalf("answer deny: %v", err)
	}
	if usage, _ := s.GetMandateUsage(ctx, mandateID); usage.ReservedMinor != 0 {
		t.Fatalf("reserved after deny = %d, want 0 (released)", usage.ReservedMinor)
	}
	settled := effectByIndex(t, s, op.ID, eff.EffectIndex)
	if settled.Status != storage.EffectDenied {
		t.Fatalf("effect status = %q, want denied", settled.Status)
	}
}

// TestAnswerNeedDigestMismatchDenies proves a stale or redirected answer, whose
// digest does not match the pending need, is treated as a denial rather than
// authorizing the wrong effect.
func TestAnswerNeedDigestMismatchDenies(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}))
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/enroll"), op.ID)

	eff, _, err := h.ProposeEffect(ctx, criticalProposal())
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	need := onlyPendingNeed(t, s, op.ID)
	if err := svc.AnswerNeed(ctx, need.ID, NeedAnswer{Approve: true, ActionDigest: "not-the-digest"}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	settled := effectByIndex(t, s, op.ID, eff.EffectIndex)
	if settled.Status != storage.EffectDenied {
		t.Fatalf("effect status = %q, want denied on digest mismatch", settled.Status)
	}
}

// TestNeedInputOneShotDeletedOnRead proves a sealed one-shot answer is readable
// exactly once and gone afterward, so a secret the operation needed mid-flight does
// not linger at rest.
func TestNeedInputOneShotDeletedOnRead(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}))
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/enroll"), op.ID)

	// Park on an input need with no gated effect, then answer with a sealed one-shot.
	need, err := h.RequestInput(ctx, NeedRequest{Question: "what is the OTP?"})
	if err != nil {
		t.Fatalf("request input: %v", err)
	}
	if err := svc.AnswerNeed(ctx, need.ID, NeedAnswer{Approve: true, InputCiphertext: []byte("sealed-otp")}); err != nil {
		t.Fatalf("answer input: %v", err)
	}

	_, _, ct, ok, err := s.TakeOperationNeedInput(ctx, need.ID)
	if err != nil || !ok || string(ct) != "sealed-otp" {
		t.Fatalf("take input: ok=%v ct=%q err=%v", ok, ct, err)
	}
	if has, _ := s.HasOperationNeedInput(ctx, need.ID); has {
		t.Fatalf("input still present after read, want deleted")
	}
}

// TestNeedExpiryWakesBlockedAndResumes proves a hold that lapses is expired by the
// sweep: the operation returns to running with a blocked parent wake, so a decision
// that never arrives never strands the operation.
func TestNeedExpiryWakesBlockedAndResumes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/enroll"), op.ID)

	past := time.Now().UTC().Add(-time.Minute)
	need, err := h.RequestInput(ctx, NeedRequest{Question: "supply the code", ExpiresAt: &past})
	if err != nil {
		t.Fatalf("request input: %v", err)
	}

	expired, err := s.ListExpiredPendingNeeds(ctx, time.Now().UTC(), 10)
	if err != nil || len(expired) == 0 {
		t.Fatalf("expired list = %d err=%v, want the lapsed need", len(expired), err)
	}
	if _, err := s.ExpireOperationNeed(ctx, need.ID, time.Now().UTC()); err != nil {
		t.Fatalf("expire: %v", err)
	}

	resumed, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get resumed: %v", err)
	}
	if resumed.Status != storage.OpRunning {
		t.Fatalf("status = %q, want running after expiry", resumed.Status)
	}
	got, err := s.GetOperationNeed(ctx, need.ID)
	if err != nil || got.Status != storage.NeedExpired {
		t.Fatalf("need status = %q err=%v, want expired", got.Status, err)
	}
	if n := undeliveredWakesFor(t, s, op.ID); n < 1 {
		t.Fatalf("blocked wakes = %d, want at least the one from expiry", n)
	}
}

func effectByIndex(t *testing.T, s *storage.Store, opID string, index int) storage.OperationEffect {
	t.Helper()
	eff, err := s.GetOperationEffect(context.Background(), opID, index)
	if err != nil {
		t.Fatalf("get effect %d: %v", index, err)
	}
	return eff
}

func onlyPendingNeed(t *testing.T, s *storage.Store, opID string) storage.OperationNeed {
	t.Helper()
	needs, err := s.ListPendingOperationNeeds(context.Background(), opID)
	if err != nil || len(needs) != 1 {
		t.Fatalf("pending needs = %d err=%v, want exactly 1", len(needs), err)
	}
	return needs[0]
}

// TestWorkspaceNeedsNameTheirMandate proves the workspace listing carries each
// need's mandate, so a person's queue can link the ask to its job, and that the
// mandate and status filters narrow it.
func TestWorkspaceNeedsNameTheirMandate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/enroll"), op.ID)
	p := criticalProposal()
	p.Hold = true
	if _, _, err := h.ProposeEffect(ctx, p); err != nil {
		t.Fatalf("propose: %v", err)
	}

	needs, err := s.ListOrgOperationNeeds(ctx, orgID, "test", []string{storage.NeedPending}, mandateID, 10, nil, nil)
	if err != nil || len(needs) != 1 {
		t.Fatalf("pending needs for the mandate = %+v, %v; want one", needs, err)
	}
	if needs[0].MandateID != mandateID || needs[0].OperationID != op.ID {
		t.Fatalf("need = %+v, want mandate %s and operation %s", needs[0], mandateID, op.ID)
	}
	if other, err := s.ListOrgOperationNeeds(ctx, orgID, "test", nil, "mnd_other", 10, nil, nil); err != nil || len(other) != 0 {
		t.Fatalf("needs for another mandate = %+v, %v; want none", other, err)
	}
	if answered, err := s.ListOrgOperationNeeds(ctx, orgID, "test", []string{storage.NeedAnswered}, "", 10, nil, nil); err != nil || len(answered) != 0 {
		t.Fatalf("answered needs = %+v, %v; want none", answered, err)
	}
}

// TestCancelWakesAnOperationParkedOnANeed proves Stop ends a parked loop
// operation now. Nothing leases a parked operation, so before this the cancel
// stamp sat unread until the need expired.
func TestCancelWakesAnOperationParkedOnANeed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}))
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/enroll"), op.ID)

	p := criticalProposal()
	p.AmountMinor = 5_00
	eff, _, err := h.ProposeEffect(ctx, p)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	// Opening the need without Hold parked the operation and let its lease go.
	need := onlyPendingNeed(t, s, op.ID)

	if _, err := svc.Cancel(ctx, op.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	woken, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get operation: %v", err)
	}
	if woken.Status != storage.OpRunning || woken.CancelRequestedAt == nil {
		t.Fatalf("status = %q canceled=%v, want running with the cancel stamped for its driver", woken.Status, woken.CancelRequestedAt != nil)
	}
	if got, _ := s.GetOperationNeed(ctx, need.ID); got.Status != storage.NeedCanceled {
		t.Fatalf("need status = %q, want canceled", got.Status)
	}
	if settled := effectByIndex(t, s, op.ID, eff.EffectIndex); settled.Status != storage.EffectDenied {
		t.Fatalf("effect status = %q, want denied", settled.Status)
	}
	if usage, _ := s.GetMandateUsage(ctx, mandateID); usage.ReservedMinor != 0 {
		t.Fatalf("reserved = %d, want 0 (released)", usage.ReservedMinor)
	}
}

// TestCancelLeavesALeasedWaitAlone proves a driver waiting in place keeps its
// operation: it polls the cancel stamp itself and settles with its session.
func TestCancelLeavesALeasedWaitAlone(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	svc := NewService(s, WithClock(realClock{}))
	op := claimLoopOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0")
	h := leaseGuardedHandle(t, s, guardFor("phone.call/enroll"), op.ID)
	p := criticalProposal()
	p.Hold = true
	if _, _, err := h.ProposeEffect(ctx, p); err != nil {
		t.Fatalf("propose: %v", err)
	}
	need := onlyPendingNeed(t, s, op.ID)

	if _, err := svc.Cancel(ctx, op.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got, _ := s.GetOperationNeed(ctx, need.ID); got.Status != storage.NeedPending {
		t.Fatalf("need status = %q, want pending while a driver holds the lease", got.Status)
	}
	if err := h.Reload(ctx); err != nil || !h.Stopped() {
		t.Fatalf("leased driver sees stop = %v (err %v), want true", h.Stopped(), err)
	}
}
