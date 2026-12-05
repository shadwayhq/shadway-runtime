package browser_test

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/steeltest"
)

func newSessions(t *testing.T) (browser.Sessions, *steeltest.Server) {
	t.Helper()
	srv := steeltest.NewServer()
	t.Cleanup(srv.Close)
	p, err := browser.New(browser.Config{
		APIKey: steeltest.APIKey, BaseURL: srv.URL(),
		Store: newMemStore(), Clock: memClock{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p.Sessions(), srv
}

func TestSessionsRoundTrip(t *testing.T) {
	s, srv := newSessions(t)
	ctx := context.Background()
	srv.ScriptFrames([]byte("frame-one"), []byte("frame-two"))

	state, err := s.Start(ctx, browser.StartSpec{
		SessionID:      "11111111-1111-4111-8111-111111111111",
		TimeoutMinutes: 15, ViewportWidth: 1280, ViewportHeight: 800,
	})
	if err != nil || !state.Live || state.ID == "" {
		t.Fatalf("start = %+v, %v", state, err)
	}
	if state.ReplayRef == "" {
		t.Error("start should capture the replay ref")
	}

	srv.SetSessionURL(state.ID, "https://portal.example.com/orders?token=secret")
	got, err := s.Get(ctx, state.ID)
	if err != nil || !got.Live || got.CurrentURL != "https://portal.example.com/orders?token=secret" {
		t.Fatalf("get = %+v, %v", got, err)
	}

	shot, err := s.Screenshot(ctx, state.ID)
	if err != nil || string(shot.PNG) != "frame-one" {
		t.Fatalf("screenshot = %q, %v", shot.PNG, err)
	}

	acts := []browser.Act{
		{Kind: browser.ActClick, X: 100, Y: 200},
		{Kind: browser.ActDoubleClick, X: 5, Y: 6},
		{Kind: browser.ActType, Text: "PO-1042"},
		{Kind: browser.ActKey, Keys: []string{"Enter"}},
		{Kind: browser.ActScroll, X: 0, Y: 0, DeltaY: 300},
		{Kind: browser.ActMove, X: 9, Y: 9},
		{Kind: browser.ActWait, DurationMS: 500},
	}
	for _, act := range acts {
		if err := s.Act(ctx, state.ID, act); err != nil {
			t.Fatalf("act %s: %v", act.Kind, err)
		}
	}
	log := srv.Acts()
	if len(log) != len(acts) {
		t.Fatalf("act log = %d entries, want %d", len(log), len(acts))
	}
	wantActions := []string{"click_mouse", "click_mouse", "type_text", "press_key", "scroll", "move_mouse", "wait"}
	for i, want := range wantActions {
		if log[i].Action != want {
			t.Errorf("act %d = %s, want %s", i, log[i].Action, want)
		}
	}
	if log[1].NumClicks != 2 {
		t.Error("double click should send num_clicks 2")
	}
	if log[2].Text != "PO-1042" || log[4].DeltaY != 300 {
		t.Errorf("act payloads = %+v", log)
	}
	// Screenshots are observations, not acts.
	for _, a := range log {
		if a.Action == "take_screenshot" {
			t.Error("screenshot must not appear in the act log")
		}
	}

	if err := s.Release(ctx, state.ID); err != nil {
		t.Fatal(err)
	}
	got, err = s.Get(ctx, state.ID)
	if err != nil || got.Live {
		t.Fatalf("post-release get = %+v, %v; want dead", got, err)
	}
	// Releasing again is idempotent.
	if err := s.Release(ctx, state.ID); err != nil {
		t.Fatalf("double release = %v", err)
	}
}

// TestStartUnknownIsAdoptable proves the ambiguous-create discipline: a 5xx on
// create is start-unknown, is never blindly re-POSTed by the port, and — since
// the caller chose the session id — a probe can adopt the session that
// actually got created.
func TestStartUnknownIsAdoptable(t *testing.T) {
	s, srv := newSessions(t)
	ctx := context.Background()
	srv.FailStart(500)

	const sessionID = "22222222-2222-4222-8222-222222222222"
	_, err := s.Start(ctx, browser.StartSpec{SessionID: sessionID})
	if err == nil {
		t.Fatal("start should fail")
	}
	if !browser.IsStartUnknown(err) {
		t.Fatalf("start error %v should be start-unknown", err)
	}

	// The probe with the chosen id finds the session the create actually made.
	srv.FailStart(0)
	state, err := s.Get(ctx, sessionID)
	if err != nil || !state.Live {
		t.Fatalf("adopt probe = %+v, %v; want the live session", state, err)
	}
}

func TestActFailureClassification(t *testing.T) {
	s, srv := newSessions(t)
	ctx := context.Background()
	state, err := s.Start(ctx, browser.StartSpec{SessionID: "33333333-3333-4333-8333-333333333333"})
	if err != nil {
		t.Fatal(err)
	}

	// A timeout-shaped 5xx is indeterminate: the click may have landed.
	srv.FailActAt(1, 502)
	err = s.Act(ctx, state.ID, browser.Act{Kind: browser.ActClick, X: 1, Y: 2})
	if err == nil || !browser.IsIndeterminate(err) {
		t.Fatalf("5xx act error %v should be indeterminate", err)
	}

	// A dead session is definitive, not indeterminate.
	srv.KillSession(state.ID)
	err = s.Act(ctx, state.ID, browser.Act{Kind: browser.ActClick, X: 1, Y: 2})
	if err == nil || browser.IsIndeterminate(err) || !browser.IsSessionGone(err) {
		t.Fatalf("dead-session act error %v should be session-gone", err)
	}
}

// TestStartIsHeadfulAndCarriesContext proves every session asks for a headful
// browser (the only kind with a WebRTC live view) and that one session's
// cookies seed the next, which is how a rollover stays signed in.
func TestStartIsHeadfulAndCarriesContext(t *testing.T) {
	s, srv := newSessions(t)
	ctx := context.Background()
	first, err := s.Start(ctx, browser.StartSpec{SessionID: "22222222-2222-4222-8222-222222222222", TimeoutMinutes: 15})
	if err != nil {
		t.Fatal(err)
	}
	exp, ok := s.(browser.ContextExporter)
	if !ok {
		t.Fatal("Steel sessions should export their context")
	}
	blob, err := exp.ExportContext(ctx, first.ID)
	if err != nil || len(blob) == 0 {
		t.Fatalf("export = %s, %v", blob, err)
	}
	if _, err := s.Start(ctx, browser.StartSpec{SessionID: "33333333-3333-4333-8333-333333333333", TimeoutMinutes: 15, Context: blob}); err != nil {
		t.Fatal(err)
	}
	creates := srv.Creates()
	if len(creates) != 2 {
		t.Fatalf("creates = %+v", creates)
	}
	for _, c := range creates {
		if c.Headless == nil || *c.Headless {
			t.Fatalf("create %s headless = %v, want explicitly false", c.SessionID, c.Headless)
		}
	}
	if len(creates[0].SessionContext) != 0 {
		t.Fatalf("first session seeded with %s", creates[0].SessionContext)
	}
	if string(creates[1].SessionContext) != string(blob) {
		t.Fatalf("second session context = %s, want the first's %s", creates[1].SessionContext, blob)
	}
}

// TestStartCapsSessionsAtThePlanLimit proves no caller can ask the vendor for
// a session longer than the plan allows: a 30-minute run gets 15-minute
// sessions, and a shorter request is kept as asked.
func TestStartCapsSessionsAtThePlanLimit(t *testing.T) {
	s, srv := newSessions(t)
	ctx := context.Background()
	for _, minutes := range []int{30, 5} {
		if _, err := s.Start(ctx, browser.StartSpec{SessionID: liveUUID(), TimeoutMinutes: minutes}); err != nil {
			t.Fatal(err)
		}
	}
	creates := srv.Creates()
	if got := []int{creates[0].TimeoutMS, creates[1].TimeoutMS}; got[0] != 15*60_000 || got[1] != 5*60_000 {
		t.Fatalf("timeouts = %v ms, want 15 and 5 minutes", got)
	}
}
