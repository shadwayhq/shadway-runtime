package service

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestReplayAvailable(t *testing.T) {
	done := time.Now()
	cases := []struct {
		name string
		run  storage.BrowserRun
		want bool
	}{
		{"finished with a session", storage.BrowserRun{ProviderSessionID: "s", FinishedAt: &done}, true},
		{"still running", storage.BrowserRun{ProviderSessionID: "s"}, false},
		{"never got a session", storage.BrowserRun{FinishedAt: &done}, false},
		{"handled a protected value", storage.BrowserRun{ProviderSessionID: "s", FinishedAt: &done, Sensitive: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReplayAvailable(tc.run); got != tc.want {
				t.Fatalf("ReplayAvailable() = %v, want %v", got, tc.want)
			}
		})
	}
}

// countingViewer is a browser.Viewer that counts how often it is asked.
type countingViewer struct{ asks int }

func (v *countingViewer) LiveView(_ context.Context, sessionID string) (browser.LiveView, error) {
	v.asks++
	return browser.LiveView{URL: "https://live.test/" + sessionID}, nil
}

func (v *countingViewer) Recording(context.Context, string) (browser.Recording, error) {
	return browser.Recording{}, browser.ErrNoRecording
}

// TestLiveViewFollowsMasking proves the privacy rule: a run that handled a
// protected value can be watched only if its page was drawn masked.
func TestLiveViewFollowsMasking(t *testing.T) {
	cases := []struct {
		name     string
		run      storage.BrowserRun
		wantLive bool
	}{
		{"running", storage.BrowserRun{Status: "running", ProviderSessionID: "s1"}, true},
		{"sensitive and masked", storage.BrowserRun{Status: "running", ProviderSessionID: "s1", Sensitive: true, Masked: true}, true},
		{"sensitive, not masked", storage.BrowserRun{Status: "running", ProviderSessionID: "s1", Sensitive: true}, false},
		{"not running", storage.BrowserRun{Status: "waiting_input", ProviderSessionID: "s1"}, false},
		{"no session yet", storage.BrowserRun{Status: "running"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &BrowserRuns{viewer: &countingViewer{}}
			live, err := s.cachedLiveView(context.Background(), tc.run, nil)
			if err != nil {
				t.Fatal(err)
			}
			if (live != nil) != tc.wantLive {
				t.Fatalf("live = %+v, want live %v", live, tc.wantLive)
			}
		})
	}
}

// TestLiveViewCacheAsksOncePerSession proves a stream asks the vendor for a
// view only when the run moves to a new session.
func TestLiveViewCacheAsksOncePerSession(t *testing.T) {
	v := &countingViewer{}
	s := &BrowserRuns{viewer: v}
	var cache LiveCache
	run := storage.BrowserRun{Status: "running", ProviderSessionID: "s1"}
	for i := 0; i < 3; i++ {
		live, err := s.cachedLiveView(context.Background(), run, &cache)
		if err != nil || live == nil || live.URL != "https://live.test/s1" {
			t.Fatalf("read %d = %+v, %v", i, live, err)
		}
	}
	run.ProviderSessionID = "s2"
	live, _ := s.cachedLiveView(context.Background(), run, &cache)
	if live == nil || live.URL != "https://live.test/s2" || v.asks != 2 {
		t.Fatalf("after swap live = %+v, asks = %d; want the new session, asked twice in all", live, v.asks)
	}
}

func TestVisitLiveState(t *testing.T) {
	cases := []struct {
		name  string
		visit BrowserVisit
		want  string
	}{
		{"watchable", BrowserVisit{Live: &browser.LiveView{URL: "https://x"}, Run: storage.BrowserRun{Status: "running"}}, LiveStateLive},
		{"moving to a new session", BrowserVisit{Run: storage.BrowserRun{Status: "running"}}, LiveStateConnecting},
		{"starting", BrowserVisit{Run: storage.BrowserRun{Status: "starting"}}, LiveStateConnecting},
		{"protected value, unmasked", BrowserVisit{Run: storage.BrowserRun{Status: "running", Sensitive: true}}, LiveStatePrivate},
		{"paused for an answer", BrowserVisit{Run: storage.BrowserRun{Status: "waiting_input"}}, LiveStateClosed},
		{"finished", BrowserVisit{Run: storage.BrowserRun{Status: "completed"}}, LiveStateClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.visit.LiveState(); got != tc.want {
				t.Fatalf("LiveState() = %q, want %q", got, tc.want)
			}
		})
	}
}
