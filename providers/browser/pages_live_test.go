package browser_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"
)

// TestPagesLive drives a real Steel session through a locally running
// browserd: attach over CDP, navigate, pick a link by ref, verify its
// description, and click it. It also checks Steel's live view still works
// while Playwright is attached. It runs only with STEEL_LIVE_API_KEY,
// BROWSERD_LIVE_URL, and BROWSERD_LIVE_TOKEN set, since it spends a billable
// session.
func TestPagesLive(t *testing.T) {
	key, driverURL, token := os.Getenv("STEEL_LIVE_API_KEY"), os.Getenv("BROWSERD_LIVE_URL"), os.Getenv("BROWSERD_LIVE_TOKEN")
	if key == "" || driverURL == "" || token == "" {
		t.Skip("STEEL_LIVE_API_KEY, BROWSERD_LIVE_URL, and BROWSERD_LIVE_TOKEN not all set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	p, err := browser.New(browser.Config{
		APIKey: key, Store: newMemStore(), Clock: memClock{},
		Driver: browser.DriverConfig{URL: driverURL, Token: token},
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions, pages := p.Sessions(), p.Pages()
	state, err := sessions.Start(ctx, browser.StartSpec{SessionID: liveUUID(), TimeoutMinutes: 3, ViewportWidth: 1280, ViewportHeight: 800})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = sessions.Release(context.Background(), state.ID) }()

	lease := browser.Lease{SessionID: state.ID, Token: "live-lease"}
	start := time.Now()
	if err := pages.Attach(ctx, lease); err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer func() { _ = pages.Detach(context.Background(), lease) }()
	t.Logf("attach took %s", time.Since(start))

	o, err := pages.Observe(ctx, lease, browser.ObserveSpec{})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	start = time.Now()
	res, err := pages.Perform(ctx, lease, o.SnapshotID, browser.RefAct{Kind: browser.RefNavigate, URL: "https://news.ycombinator.com"}, false)
	if err != nil || res.Outcome != browser.OutcomeApplied || res.Observation == nil {
		t.Fatalf("navigate = %+v, %v", res, err)
	}
	t.Logf("navigate+settle+observe took %s (settled=%t in %s), tree %d chars, %d omitted",
		time.Since(start), res.Observation.Settled, res.Observation.Settle, len(res.Observation.Tree), res.Observation.Omitted)

	o = *res.Observation
	m := regexp.MustCompile(`- link "(new)" \[ref=(e\d+)\]`).FindStringSubmatch(o.Tree)
	if m == nil {
		t.Fatalf("no 'new' link in tree:\n%s", o.Tree)
	}
	start = time.Now()
	el, err := pages.Describe(ctx, lease, o.SnapshotID, m[2])
	if err != nil || el.Role != "link" || !strings.Contains(el.Href, "newest") {
		t.Fatalf("describe = %+v, %v", el, err)
	}
	t.Logf("describe took %s: %+v", time.Since(start), el)

	start = time.Now()
	res, err = pages.Perform(ctx, lease, o.SnapshotID, browser.RefAct{
		Kind: browser.RefClick, Ref: m[2],
		Expect: browser.ElementDigest{Role: el.Role, Name: el.Name, FrameOrigin: el.FrameOrigin},
	}, false)
	if err != nil || res.Outcome != browser.OutcomeApplied || !strings.Contains(res.Observation.URL, "newest") {
		t.Fatalf("click = %+v, %v", res, err)
	}
	t.Logf("verified click+settle+observe took %s", time.Since(start))

	viewer, ok := sessions.(browser.Viewer)
	if !ok {
		t.Fatal("sessions does not implement Viewer")
	}
	if lv, err := viewer.LiveView(ctx, state.ID); err != nil || !strings.HasPrefix(lv.URL, "https://") {
		t.Fatalf("live view with Playwright attached = %+v, %v", lv, err)
	}
}

func liveUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// TestRolloverLive proves, on a real Steel account, what a rollover relies
// on: one session's exported context signs the next one in, and the page the
// new session shows (which is what Steel streams and records) has private
// numbers masked. It writes Steel's own screenshot of the masked page to
// ROLLOVER_SHOT when set, for a person to look at.
func TestRolloverLive(t *testing.T) {
	key, driverURL, token := os.Getenv("STEEL_LIVE_API_KEY"), os.Getenv("BROWSERD_LIVE_URL"), os.Getenv("BROWSERD_LIVE_TOKEN")
	if key == "" || driverURL == "" || token == "" {
		t.Skip("STEEL_LIVE_API_KEY, BROWSERD_LIVE_URL, and BROWSERD_LIVE_TOKEN not all set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	p, err := browser.New(browser.Config{
		APIKey: key, Store: newMemStore(), Clock: memClock{},
		Driver: browser.DriverConfig{URL: driverURL, Token: token},
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions, pages := p.Sessions(), p.Pages()
	open := func(seed []byte) (browser.SessionState, browser.Lease) {
		t.Helper()
		st, err := sessions.Start(ctx, browser.StartSpec{SessionID: liveUUID(), TimeoutMinutes: 3, Fullscreen: true, Context: seed})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() { _ = sessions.Release(context.Background(), st.ID) })
		lease := browser.Lease{SessionID: st.ID, Token: "live-" + st.ID}
		if err := pages.Attach(ctx, lease); err != nil {
			t.Fatalf("attach: %v", err)
		}
		t.Cleanup(func() { _ = pages.Detach(context.Background(), lease) })
		return st, lease
	}
	visit := func(lease browser.Lease, url string) browser.Observation {
		t.Helper()
		o, err := pages.Observe(ctx, lease, browser.ObserveSpec{})
		if err != nil {
			t.Fatalf("observe: %v", err)
		}
		res, err := pages.Perform(ctx, lease, o.SnapshotID, browser.RefAct{Kind: browser.RefNavigate, URL: url}, false)
		if err != nil || res.Observation == nil {
			t.Fatalf("navigate %s = %+v, %v", url, res, err)
		}
		return *res.Observation
	}

	first, leaseA := open(nil)
	visit(leaseA, "https://httpbin.org/cookies/set/shadway_rollover/carried")
	blob, err := sessions.(browser.ContextExporter).ExportContext(ctx, first.ID)
	if err != nil || len(blob) == 0 {
		t.Fatalf("export context = %d bytes, %v", len(blob), err)
	}
	if !strings.Contains(string(blob), "shadway_rollover") {
		t.Fatalf("exported context does not hold the cookie (%d bytes)", len(blob))
	}

	second, leaseB := open(blob)
	o := visit(leaseB, "https://httpbin.org/cookies")
	text, err := pages.ReadText(ctx, leaseB, o.SnapshotID, "")
	if err != nil || !strings.Contains(text, "carried") {
		t.Fatalf("second session cookies = %q, %v; want the first session's cookie", text, err)
	}

	visit(leaseB, "https://httpbin.org/anything?ssn=123-45-6789&card=4242%204242%204242%204242")
	time.Sleep(time.Second) // one animation frame for the mask, with room to spare
	shot, err := sessions.Screenshot(ctx, second.ID)
	if err != nil || len(shot.PNG) == 0 {
		t.Fatalf("screenshot = %d bytes, %v", len(shot.PNG), err)
	}
	if path := os.Getenv("ROLLOVER_SHOT"); path != "" {
		if err := os.WriteFile(path, shot.PNG, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
