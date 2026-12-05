package browser_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/steeltest"
)

func newTestProvider(t *testing.T, store browser.RunStore) *browser.Provider {
	t.Helper()
	srv := steeltest.NewServer()
	t.Cleanup(srv.Close)
	p, err := browser.New(browser.Config{
		APIKey:  steeltest.APIKey,
		BaseURL: srv.URL(),
		Store:   store,
		Clock:   memClock{now: time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func runExecution(opKey, objective, startURL string) shadway.Execution {
	return shadway.Execution{
		Action: shadway.Action{Name: browser.ActionRun, Params: map[string]any{
			"objective": objective,
			"start_url": startURL,
		}},
		IdempotencyKey: opKey,
	}
}

func TestRunRejectsNonHTTPURL(t *testing.T) {
	store := newMemStore()
	ch := newTestProvider(t, store).Descriptor().Channel

	for _, raw := range []string{
		"javascript:alert(1)",
		"file:///etc/passwd",
		"portal.example.com", // no scheme
		"https://",           // no host
		"",
	} {
		res, err := ch.Execute(context.Background(), runExecution("exec:t1:0:0", "objective", raw))
		if err != nil {
			t.Fatalf("start_url %q: %v", raw, err)
		}
		if res.OK || res.Err != browser.ErrCodeInvalidURL {
			t.Errorf("start_url %q = {OK:%v Err:%q}, want invalid_url", raw, res.OK, res.Err)
		}
	}
	if store.mints() != 0 {
		t.Errorf("rejected URLs minted %d runs, want 0", store.mints())
	}
}

func TestRunReplayIsStableAndDriftIsRejected(t *testing.T) {
	store := newMemStore()
	ch := newTestProvider(t, store).Descriptor().Channel
	ctx := context.Background()

	first, err := ch.Execute(ctx, runExecution("exec:t1:0:0", "check the portal", "https://portal.example.com"))
	if err != nil || !first.OK {
		t.Fatalf("place = %+v, %v", first, err)
	}
	runID, _ := first.Output["run_id"].(string)
	if runID == "" || first.Output["run_status"] != browser.RunQueued {
		t.Fatalf("placement output = %v", first.Output)
	}

	// An identical replay returns the identical placement, even after the run
	// has moved on.
	rec, _ := store.GetRun(ctx, "exec:t1:0:0")
	rec.Status = browser.RunCompleted
	store.seed(rec)
	replay, err := ch.Execute(ctx, runExecution("exec:t1:0:0", "check the portal", "https://portal.example.com"))
	if err != nil || !replay.OK || replay.Output["run_id"] != runID || replay.Output["run_status"] != browser.RunQueued {
		t.Fatalf("replay = %+v, %v; want the original placement", replay, err)
	}
	if store.mints() != 1 {
		t.Fatalf("replay minted a second run (%d mints)", store.mints())
	}

	// A drifted payload under the same key is refused.
	drift, err := ch.Execute(ctx, runExecution("exec:t1:0:0", "buy a yacht", "https://portal.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if drift.OK || drift.Err != browser.ErrCodeRunRejected {
		t.Errorf("drifted replay = {OK:%v Err:%q}, want run_rejected", drift.OK, drift.Err)
	}
}

func TestRunSnapshotsProtectedAliasesAndBindsThemToReplay(t *testing.T) {
	store := newMemStore()
	ch := newTestProvider(t, store).Descriptor().Channel
	ctx := context.Background()
	ex := runExecution("exec:t1:0:0", "complete the form", "https://portal.example.com")
	ex.Action.Params["protected_aliases"] = []any{"member_id", "identity_ssn", "member_id"}
	if result, err := ch.Execute(ctx, ex); err != nil || !result.OK {
		t.Fatalf("place = %+v, %v", result, err)
	}
	rec, err := store.GetRun(ctx, "exec:t1:0:0")
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.ProtectedAliases; len(got) != 2 || got[0] != "identity_ssn" || got[1] != "member_id" {
		t.Fatalf("protected aliases = %v", got)
	}

	drift := runExecution("exec:t1:0:0", "complete the form", "https://portal.example.com")
	drift.Action.Params["protected_aliases"] = []any{"identity_ssn"}
	result, err := ch.Execute(ctx, drift)
	if err != nil {
		t.Fatal(err)
	}
	if result.OK || result.Err != browser.ErrCodeRunRejected {
		t.Fatalf("drifted aliases = %+v, want run_rejected", result)
	}
}

func TestGetRunOwnership(t *testing.T) {
	store := newMemStore()
	ch := newTestProvider(t, store).Descriptor().Channel
	ctx := context.Background()
	store.seed(browser.RunRecord{
		OperationID: "exec:task-a:0:0", TaskID: "task-a",
		RunID: "brn_0123456789ABCDEFGHJKOWNED", Status: browser.RunRunning,
	})

	read := func(key string) shadway.Result {
		res, err := ch.Execute(ctx, shadway.Execution{
			Action: shadway.Action{Name: browser.ActionGetRun,
				Params: map[string]any{"run_id": "brn_0123456789ABCDEFGHJKOWNED"}},
			IdempotencyKey: key,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if res := read("exec:task-a:5:0"); !res.OK || res.Output["run_status"] != browser.RunRunning {
		t.Errorf("owner read = %+v, want the run", res)
	}
	// A foreign task and a malformed key both fail identically.
	for _, key := range []string{"exec:task-b:0:0", "not-a-loop-key", ""} {
		if res := read(key); res.OK || res.Err != browser.ErrCodeReadFailed {
			t.Errorf("key %q = {OK:%v Err:%q}, want read_failed", key, res.OK, res.Err)
		}
	}
}

// TestGetRunNeverLeaksReplayRef proves no output field carries a vendor URL:
// the record's replay state surfaces only as the replay_available boolean.
func TestGetRunNeverLeaksReplayRef(t *testing.T) {
	store := newMemStore()
	ch := newTestProvider(t, store).Descriptor().Channel
	store.seed(browser.RunRecord{
		OperationID: "exec:task-a:0:0", TaskID: "task-a",
		RunID: "brn_0123456789ABCDEFGHJKREPL", Status: browser.RunCompleted,
		ResultSummary: "done", ReplayAvailable: true,
	})
	res, err := ch.Execute(context.Background(), shadway.Execution{
		Action: shadway.Action{Name: browser.ActionGetRun,
			Params: map[string]any{"run_id": "brn_0123456789ABCDEFGHJKREPL"}},
		IdempotencyKey: "exec:task-a:1:0",
	})
	if err != nil || !res.OK {
		t.Fatalf("read = %+v, %v", res, err)
	}
	if res.Output["replay_available"] != true {
		t.Error("replay_available should be true")
	}
	for key, val := range res.Output {
		if s, ok := val.(string); ok && key != "run_id" && key != "run_status" && key != "result_summary" && key != "error_code" && key != "current_url" {
			t.Errorf("unexpected string output %q=%q", key, s)
		}
	}
}
