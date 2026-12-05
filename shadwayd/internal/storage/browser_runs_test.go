package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func seedBrowserRun(t *testing.T, s *Store) (orgID, taskID, opID string) {
	t.Helper()
	orgID, mandateID := seedMandate(t, s)
	taskID = mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	return orgID, taskID, "exec:" + mandateID + ":0:0"
}

// containsRun reports whether a lease batch includes the given operation id.
// The test database is shared, so assertions filter for their own runs instead
// of counting the batch.
func containsRun(runs []BrowserRun, opID string) bool {
	for _, r := range runs {
		if r.OperationID == opID {
			return true
		}
	}
	return false
}

// leaseOne claims runs until op's run is held and returns its fence token.
func leaseOne(t *testing.T, s *Store, opID string) string {
	t.Helper()
	token := "lease-" + opID
	now := time.Now()
	runs, err := s.LeaseBrowserRuns(context.Background(), token, now.Add(time.Minute), now, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.OperationID == opID {
			return token
		}
	}
	t.Fatalf("lease did not claim %s", opID)
	return ""
}

// TestBrowserRunClaimReplay proves the two-phase claim inserts once: a replay
// under the same operation id gets the original record back and creates
// nothing — the floor of the run's at-most-once placement.
func TestBrowserRunClaimReplay(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)

	claim := NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
		Objective: "check the vendor portal", StartURL: "https://portal.example.com",
		Prohibitions: []string{"no purchases"}, MaxSteps: 40, MaxMinutes: 15,
		ViewportWidth: 1280, ViewportHeight: 800,
		Model: "anthropic/claude-vision", RequestHash: "h1",
	}
	first, inserted, err := s.ClaimBrowserRun(ctx, claim)
	if err != nil || !inserted {
		t.Fatalf("first claim inserted=%v err=%v, want inserted", inserted, err)
	}
	if first.Status != BrowserRunQueued || first.ID == "" {
		t.Fatalf("fresh claim = %+v, want queued with a brn id", first)
	}
	replay, inserted, err := s.ClaimBrowserRun(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	if inserted || replay.ID != first.ID {
		t.Fatalf("replay inserted=%v id=%s, want original %s", inserted, replay.ID, first.ID)
	}
	if got, err := s.GetBrowserRunByID(ctx, first.ID); err != nil || got.OperationID != opID {
		t.Fatalf("GetBrowserRunByID = %+v, %v", got, err)
	}
}

// TestListBrowserRunsByMandate proves the mandate listing finds a run through
// its task and stays inside the tenant scope.
func TestListBrowserRunsByMandate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)
	mandateID := taskID // seedBrowserRun's task shares its mandate's id

	run, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
		Objective: "read the front page", StartURL: "https://news.example.com",
		MaxSteps: 10, MaxMinutes: 5, ViewportWidth: 1280, ViewportHeight: 800,
		Model: "m", RequestHash: "h",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ListBrowserRunsByMandate(ctx, orgID, "test", mandateID, 10, nil, nil)
	if err != nil || len(got) != 1 || got[0].ID != run.ID {
		t.Fatalf("list = %+v, %v; want the one run", got, err)
	}
	if got, err := s.ListBrowserRunsByMandate(ctx, "org_other", "test", mandateID, 10, nil, nil); err != nil || len(got) != 0 {
		t.Fatalf("other tenant list = %+v, %v; want none", got, err)
	}
	if got, err := s.ListBrowserRunsByMandate(ctx, orgID, "live", mandateID, 10, nil, nil); err != nil || len(got) != 0 {
		t.Fatalf("other mode list = %+v, %v; want none", got, err)
	}
	after, id := run.CreatedAt, run.ID
	if got, err := s.ListBrowserRunsByMandate(ctx, orgID, "test", mandateID, 10, &after, &id); err != nil || len(got) != 0 {
		t.Fatalf("list after the only run = %+v, %v; want none", got, err)
	}
}

func TestMirrorBrowserRunSessionResetsStartOnReopen(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)
	if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
		MaxSteps: 10, MaxMinutes: 15, RequestHash: "reopen",
	}); err != nil {
		t.Fatal(err)
	}
	first := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	second := first.Add(45 * time.Minute)
	if err := s.MirrorBrowserRunSession(ctx, opID, BrowserRunUpdate{
		Status: BrowserRunRunning, ProviderSessionID: "session-first", StartedAt: &first,
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.MirrorBrowserRunSession(ctx, opID, BrowserRunUpdate{
		Status: BrowserRunWaitingInput,
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.MirrorBrowserRunSession(ctx, opID, BrowserRunUpdate{
		Status: BrowserRunRunning, ProviderSessionID: "session-second", StartedAt: &second,
	}, 0); err != nil {
		t.Fatal(err)
	}
	run, err := s.GetBrowserRun(ctx, opID)
	if err != nil {
		t.Fatal(err)
	}
	if run.ProviderSessionID != "session-second" || run.StartedAt == nil || !run.StartedAt.Equal(second) {
		t.Fatalf("reopened session = %q started %v, want second start %v", run.ProviderSessionID, run.StartedAt, second)
	}
	// A same-session mirror cannot restart its clock on a replay.
	later := second.Add(time.Minute)
	if err := s.MirrorBrowserRunSession(ctx, opID, BrowserRunUpdate{
		Status: BrowserRunRunning, ProviderSessionID: "session-second", StartedAt: &later,
	}, 0); err != nil {
		t.Fatal(err)
	}
	run, err = s.GetBrowserRun(ctx, opID)
	if err != nil {
		t.Fatal(err)
	}
	if run.StartedAt == nil || !run.StartedAt.Equal(second) {
		t.Fatalf("same-session replay changed start to %v", run.StartedAt)
	}
}

// TestBrowserRunClaimWithOperationLinksParent proves a run placed as a child of a
// live operation writes the parent/origin linkage onto its operation row, so the
// child's terminal wake can fold back into the operation that spawned it.
func TestBrowserRunClaimWithOperationLinksParent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, _ := seedBrowserRun(t, s)
	mandateID := taskID

	parent, _, err := s.ClaimOperation(ctx, NewOperation{
		ExecutionKey: "exec:" + taskID + ":parent", OrgID: orgID, Mode: "test", TaskID: taskID,
		MandateID: mandateID, Kind: "phone.call", RunMode: RunModeEvent, MaxOpenPerMandate: 8,
	})
	if err != nil {
		t.Fatalf("claim parent: %v", err)
	}

	_, child, inserted, err := s.ClaimBrowserRunWithOperation(ctx, NewBrowserRun{
		OperationID: "exec:" + taskID + ":inv:iv1", OrgID: orgID, Mode: "test", TaskID: taskID,
		Objective: "look up the order", StartURL: "https://shop.example.com",
		MaxSteps: 20, MaxMinutes: 5, RequestHash: "h",
		ParentOperationID: parent.ID, OriginInvocationID: "inv_origin1",
	}, mandateID, nil, 0)
	if err != nil || !inserted {
		t.Fatalf("claim child run+op: inserted=%v err=%v", inserted, err)
	}
	if child.ParentOperationID != parent.ID {
		t.Fatalf("child parent = %q, want %q", child.ParentOperationID, parent.ID)
	}
	if child.OriginInvocationID != "inv_origin1" {
		t.Fatalf("child origin = %q, want inv_origin1", child.OriginInvocationID)
	}
	reloaded, err := s.GetOperation(ctx, child.ID)
	if err != nil {
		t.Fatalf("reload child: %v", err)
	}
	if reloaded.ParentOperationID != parent.ID || reloaded.OriginInvocationID != "inv_origin1" {
		t.Fatalf("reloaded linkage = %q/%q, want %q/inv_origin1",
			reloaded.ParentOperationID, reloaded.OriginInvocationID, parent.ID)
	}
}

// TestBrowserRunAdvanceFencedAndMonotonic proves every advance requires the
// current fence token and that status never regresses.
func TestBrowserRunAdvanceFencedAndMonotonic(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)
	if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
	}); err != nil {
		t.Fatal(err)
	}
	token := leaseOne(t, s, opID)

	if _, err := s.AdvanceBrowserRun(ctx, opID, "stale-token", BrowserRunUpdate{Status: BrowserRunStarting}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("advance with wrong token = %v, want ErrLeaseLost", err)
	}
	sessionID := "sess_" + ids.New("x")
	run, err := s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{
		Status: BrowserRunRunning, ProviderSessionID: sessionID,
	})
	if err != nil || run.Status != BrowserRunRunning || run.ProviderSessionID != sessionID {
		t.Fatalf("advance = %+v, %v", run, err)
	}
	// A regression attempt leaves the status untouched.
	run, err = s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{Status: BrowserRunStarting})
	if err != nil || run.Status != BrowserRunRunning {
		t.Fatalf("regressed to %s, %v; want running kept", run.Status, err)
	}
	run, err = s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{
		Status: BrowserRunCompleted, ResultSummary: "done",
	})
	if err != nil || run.Status != BrowserRunCompleted {
		t.Fatalf("terminal advance = %+v, %v", run, err)
	}
	// Terminal is a resting state.
	run, err = s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{Status: BrowserRunFailed})
	if err != nil || run.Status != BrowserRunCompleted {
		t.Fatalf("post-terminal advance = %+v, %v; want completed kept", run, err)
	}
}

// TestBrowserRunLeaseTakeover proves an expired lease is reclaimable, the new
// token fences out the old holder, and renewal under the old token reports the
// loss.
func TestBrowserRunLeaseTakeover(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)
	if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// Worker A claims with an already-expired lease (simulating a stall).
	runs, err := s.LeaseBrowserRuns(ctx, "worker-a", now.Add(-time.Second), now, 0, 1000)
	if err != nil || !containsRun(runs, opID) {
		t.Fatalf("first lease = %v, %v; want %s claimed", runs, err, opID)
	}
	if _, err := s.AdvanceBrowserRun(ctx, opID, "worker-a", BrowserRunUpdate{Status: BrowserRunRunning}); err != nil {
		t.Fatal(err)
	}
	// Worker B takes over the expired in-flight run.
	runs, err = s.LeaseBrowserRuns(ctx, "worker-b", now.Add(time.Minute), now, 0, 1000)
	if err != nil || !containsRun(runs, opID) {
		t.Fatalf("takeover lease = %v, %v; want %s reclaimed", runs, err, opID)
	}
	// A's fence is gone everywhere.
	if _, err := s.AdvanceBrowserRun(ctx, opID, "worker-a", BrowserRunUpdate{Status: BrowserRunFailed}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale holder advance = %v, want ErrLeaseLost", err)
	}
	if err := s.RenewBrowserRunLease(ctx, opID, "worker-a", now.Add(time.Minute)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale holder renew = %v, want ErrLeaseLost", err)
	}
	if err := s.RenewBrowserRunLease(ctx, opID, "worker-b", now.Add(2*time.Minute)); err != nil {
		t.Fatalf("holder renew = %v", err)
	}
}

// TestBrowserRunLeaseSelection proves what a sweep claims: queued runs and
// wake-unemitted terminal runs, but never a run whose lease is live nor a
// terminal run whose wake was already emitted.
func TestBrowserRunLeaseSelection(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)
	if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token := leaseOne(t, s, opID)

	// A live lease is not reclaimable.
	runs, err := s.LeaseBrowserRuns(ctx, "intruder", now.Add(time.Minute), now, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if containsRun(runs, opID) {
		t.Fatal("a live queued lease was stolen")
	}

	// Settle terminal without emitting the wake: the sweep reclaims it.
	if _, err := s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{Status: BrowserRunFailed, ErrorCode: "agent_failed"}); err != nil {
		t.Fatal(err)
	}
	past := now.Add(2 * time.Minute)
	runs, err = s.LeaseBrowserRuns(ctx, "waker", past.Add(time.Minute), past, 0, 1000)
	if err != nil || !containsRun(runs, opID) {
		t.Fatalf("wake sweep = %v, %v; want the settled run", runs, err)
	}
	if err := s.MarkBrowserRunWakeEmitted(ctx, opID, "waker"); err != nil {
		t.Fatal(err)
	}
	// Marked runs stop being claimed.
	later := past.Add(2 * time.Minute)
	runs, err = s.LeaseBrowserRuns(ctx, "waker2", later.Add(time.Minute), later, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if containsRun(runs, opID) {
		t.Fatal("a wake-emitted terminal run was reclaimed")
	}
	// Marking again under the retired token is an idempotent success.
	if err := s.MarkBrowserRunWakeEmitted(ctx, opID, "waker"); err != nil {
		t.Fatalf("re-mark = %v, want nil", err)
	}
}

// TestBrowserRunPerOrgCap proves a tenant with the cap's worth of in-flight
// runs cannot claim more queued work, while another tenant still can.
func TestBrowserRunPerOrgCap(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgA, taskA, opA1 := seedBrowserRun(t, s)
	opA2 := opA1 + ":second"
	for _, op := range []string{opA1, opA2} {
		if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
			OperationID: op, OrgID: orgA, Mode: "test", TaskID: taskA,
		}); err != nil {
			t.Fatal(err)
		}
	}
	orgB, taskB, opB := seedBrowserRun(t, s)
	if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opB, OrgID: orgB, Mode: "test", TaskID: taskB,
	}); err != nil {
		t.Fatal(err)
	}

	// Move org A's first run in flight. leaseOne held every seeded run for a
	// minute, so the capped sweep runs at a shifted clock past that expiry.
	token := leaseOne(t, s, opA1)
	if _, err := s.AdvanceBrowserRun(ctx, opA1, token, BrowserRunUpdate{Status: BrowserRunRunning}); err != nil {
		t.Fatal(err)
	}

	// With a cap of 1, org A's second queued run must not be claimed; org B's is.
	later := time.Now().Add(2 * time.Minute)
	runs, err := s.LeaseBrowserRuns(ctx, "capped", later.Add(time.Minute), later, 1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range runs {
		got[r.OperationID] = true
	}
	if got[opA2] {
		t.Fatal("org A exceeded its in-flight cap")
	}
	if !got[opB] {
		t.Fatal("org B's queued run should have been claimed")
	}
}

// TestBrowserRunCancelRequest proves the cancel stamp lands exactly once on a
// live run and leaves a settled run untouched.
func TestBrowserRunCancelRequest(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)
	if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
	}); err != nil {
		t.Fatal(err)
	}
	run, err := s.RequestBrowserRunCancel(ctx, opID)
	if err != nil || run.CancelRequestedAt == nil {
		t.Fatalf("cancel = %+v, %v; want stamped", run, err)
	}
	stamp := *run.CancelRequestedAt
	run, err = s.RequestBrowserRunCancel(ctx, opID)
	if err != nil || run.CancelRequestedAt == nil || !run.CancelRequestedAt.Equal(stamp) {
		t.Fatalf("second cancel = %+v, %v; want original stamp kept", run, err)
	}

	token := leaseOne(t, s, opID)
	if _, err := s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{Status: BrowserRunCanceled}); err != nil {
		t.Fatal(err)
	}
	run, err = s.RequestBrowserRunCancel(ctx, opID)
	if err != nil || run.Status != BrowserRunCanceled {
		t.Fatalf("cancel of settled run = %+v, %v; want the terminal row back", run, err)
	}
	if _, err := s.RequestBrowserRunCancel(ctx, "exec:absent:0:0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel of unknown run = %v, want ErrNotFound", err)
	}
}
