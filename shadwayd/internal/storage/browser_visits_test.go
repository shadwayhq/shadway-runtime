package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func claimTestRun(t *testing.T, s *Store) BrowserRun {
	t.Helper()
	orgID, taskID, opID := seedBrowserRun(t, s)
	run, _, err := s.ClaimBrowserRun(context.Background(), NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
		Objective: "add the new hire", StartURL: "https://portal.example.com",
		MaxSteps: 40, MaxMinutes: 15, ViewportWidth: 1280, ViewportHeight: 800,
	})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// TestBrowserVisitStepsGroupActs proves a visit reads as named steps: acts
// described the same way share one step, a new description closes the last
// as done, and settling closes whatever was left working.
func TestBrowserVisitStepsGroupActs(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	run := claimTestRun(t, s)

	for _, text := range []string{"Signing in", "Signing in", "Filling in Jun's name", "Filling in Jun's name", "Filling in Jun's name"} {
		if _, err := s.AppendBrowserVisitAct(ctx, run, text, "https://portal.example.com/x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.EndOpenBrowserVisitSteps(ctx, run.ID, VisitStepDone); err != nil {
		t.Fatal(err)
	}
	steps, err := s.ListBrowserVisitSteps(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("steps = %+v, want 2", steps)
	}
	cases := []struct {
		text     string
		wantActs int
	}{{"Signing in", 2}, {"Filling in Jun's name", 3}}
	for i, tc := range cases {
		got := steps[i]
		if got.Text != tc.text || got.Acts != tc.wantActs || got.State != VisitStepDone || got.EndedAt == nil || got.Seq != i+1 {
			t.Fatalf("step %d = %+v, want %q with %d acts, done", i, got, tc.text, tc.wantActs)
		}
	}
}

// TestBrowserVisitWaitingStepReopens proves a step paused for a person picks
// back up as working, and that the run's version marker moves with every
// change a viewer would see.
func TestBrowserVisitWaitingStepReopens(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	run := claimTestRun(t, s)

	v0, err := s.BrowserRunVersion(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendBrowserVisitAct(ctx, run, "Reviewing the hire", ""); err != nil {
		t.Fatal(err)
	}
	v1, _ := s.BrowserRunVersion(ctx, run.ID)
	if _, err := s.AppendBrowserVisitAct(ctx, run, "Reviewing the hire", ""); err != nil {
		t.Fatal(err)
	}
	v2, _ := s.BrowserRunVersion(ctx, run.ID)
	if err := s.EndOpenBrowserVisitSteps(ctx, run.ID, VisitStepWaiting); err != nil {
		t.Fatal(err)
	}
	v3, _ := s.BrowserRunVersion(ctx, run.ID)
	if err := s.ReopenBrowserVisitStep(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if v0 == v1 || v1 == v2 || v2 == v3 {
		t.Fatalf("version did not move: %s %s %s %s", v0, v1, v2, v3)
	}
	steps, _ := s.ListBrowserVisitSteps(ctx, run.ID)
	if len(steps) != 1 || steps[0].State != VisitStepWorking || steps[0].EndedAt != nil {
		t.Fatalf("steps = %+v, want one working step", steps)
	}
}

// TestBrowserFramesNumberInOrder proves frames number themselves per run and
// the newest is found without listing them all.
func TestBrowserFramesNumberInOrder(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	run := claimTestRun(t, s)

	if _, err := s.LatestBrowserFrame(ctx, run.ID); err != ErrNotFound {
		t.Fatalf("latest of none = %v, want ErrNotFound", err)
	}
	for i := 0; i < 3; i++ {
		f, err := s.InsertBrowserFrame(ctx, NewBrowserFrame{
			RunID: run.ID, OrgID: run.OrgID, Mode: run.Mode, StepSeq: 1,
			ObjectKey: "frames/" + run.ID + "/x.jpg", Width: 1280, Height: 800, Bytes: 100,
			RetainUntil: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		if f.Seq != i+1 {
			t.Fatalf("frame %d seq = %d", i, f.Seq)
		}
	}
	last, err := s.LatestBrowserFrame(ctx, run.ID)
	if err != nil || last.Seq != 3 {
		t.Fatalf("latest = %+v, %v; want seq 3", last, err)
	}
}

// TestExpiredBrowserFramesAreListed proves retention finds only frames past
// their date, and a deleted frame leaves the run's count.
func TestExpiredBrowserFramesAreListed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	run := claimTestRun(t, s)
	now := time.Now().UTC()

	var old BrowserFrame
	for i, until := range []time.Time{now.Add(-time.Minute), now.Add(time.Hour)} {
		f, err := s.InsertBrowserFrame(ctx, NewBrowserFrame{
			RunID: run.ID, OrgID: run.OrgID, Mode: run.Mode, StepSeq: 1,
			ObjectKey: "frames/" + run.ID + "/x.jpg", Width: 1280, Height: 800, RetainUntil: until,
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			old = f
		}
	}
	expired, err := s.ListExpiredBrowserFrames(ctx, now, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var found int
	for _, f := range expired {
		if f.RunID != run.ID {
			continue
		}
		found++
		if f.ID != old.ID {
			t.Fatalf("expired frame %s is not the one past its date", f.ID)
		}
	}
	if found != 1 {
		t.Fatalf("expired frames for the run = %d, want 1", found)
	}
	if err := s.DeleteBrowserFrame(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CountBrowserFrames(ctx, run.ID); err != nil || n != 1 {
		t.Fatalf("count = %d, %v; want 1", n, err)
	}
}

// TestMirrorCountsSessions proves session_count advances only when the run
// moves to a different vendor session, and masked latches on.
func TestMirrorCountsSessions(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	run := claimTestRun(t, s)
	now := time.Now()
	// Session ids are unique across runs and the test database is shared,
	// so each run of this test needs its own.
	a, b := ids.New("sess"), ids.New("sess")

	updates := []BrowserRunUpdate{
		{Status: "running", ProviderSessionID: a, StartedAt: &now, Masked: true, PageTitle: "Sign in"},
		{Status: "running", ProviderSessionID: a},
		{Status: "running", ProviderSessionID: ""},
		{Status: "running", ProviderSessionID: b, StartedAt: &now},
	}
	for _, u := range updates {
		if err := s.MirrorBrowserRunSession(ctx, run.OperationID, u, 0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetBrowserRunByID(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionCount != 2 || !got.Masked || got.PageTitle != "Sign in" || got.ProviderSessionID != b {
		t.Fatalf("run = count %d masked %v title %q session %q; want 2, true, Sign in, %s",
			got.SessionCount, got.Masked, got.PageTitle, got.ProviderSessionID, b)
	}
}
