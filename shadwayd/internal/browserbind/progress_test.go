package browserbind

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// isInk reports whether a page pixel at document row y is text: lines 12px
// tall every 24px, broken into words whose gaps differ from line to line, as
// real text is.
func isInk(x, y int) bool {
	line := y / 24
	return y%24 < 12 && x > 60 && x < 900 && (x/(28+line%7*6)+line)%4 != 0
}

// frame renders a 1280x800 PNG of the page, plus optional marks (a cursor,
// new content) so tests can move specific pixels.
func frame(t *testing.T, draw func(img *image.RGBA)) []byte {
	t.Helper()
	return scrolledFrame(t, 0, draw)
}

// scrolledFrame renders the page scrolled down by offset pixels.
func scrolledFrame(t *testing.T, offset int, draw func(img *image.RGBA)) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1280, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 1280; x++ {
			c := color.RGBA{246, 246, 239, 255}
			if isInk(x, y+offset) {
				c = color.RGBA{40, 40, 40, 255}
			}
			img.Set(x, y, c)
		}
	}
	if draw != nil {
		draw(img)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func cursorAt(x, y int) func(*image.RGBA) {
	return func(img *image.RGBA) {
		for dy := 0; dy < 19; dy++ {
			for dx := 0; dx < 12; dx++ {
				img.Set(x+dx, y+dy, color.RGBA{0, 0, 0, 255})
			}
		}
	}
}

func TestSameFrameIgnoresCursorButNotContent(t *testing.T) {
	base := fingerprint(frame(t, nil))
	if base == nil {
		t.Fatal("fingerprint of a valid frame is nil")
	}
	cases := []struct {
		name     string
		draw     func(*image.RGBA)
		wantSame bool
	}{
		{"identical frame", nil, true},
		{"cursor moved onto the page", cursorAt(412, 88), true},
		{"cursor elsewhere", cursorAt(1000, 500), true},
		{"menu opened", func(img *image.RGBA) {
			for y := 100; y < 400; y++ {
				for x := 300; x < 700; x++ {
					img.Set(x, y, color.RGBA{255, 255, 255, 255})
				}
			}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameFrame(base, fingerprint(frame(t, tc.draw))); got != tc.wantSame {
				t.Fatalf("sameFrame() = %v, want %v", got, tc.wantSame)
			}
		})
	}
	if sameFrame(base, fingerprint(scrolledFrame(t, 300, nil))) {
		t.Fatal("a page scrolled by 300px compared as the same frame")
	}
	if sameFrame(base, nil) || sameFrame(nil, nil) {
		t.Fatal("an unreadable frame compared as unchanged; it must never read as a stall")
	}
}

// TestScrollOffsetCatchesWhatPixelsMiss covers a scroll down a page so even
// that two frames look alike: the scroll offset still tells them apart, and an
// unread offset never turns a real change into a stall.
func TestScrollOffsetCatchesWhatPixelsMiss(t *testing.T) {
	same := fingerprint(frame(t, nil))
	top, down := 0, 480
	a := pageState{url: "https://example.com/", frame: same, scroll: &top}
	b := pageState{url: "https://example.com/", frame: same, scroll: &down}
	if samePage(a, b) {
		t.Fatal("pages at different scroll offsets compared as the same")
	}
	b.scroll = nil
	if !samePage(a, b) {
		t.Fatal("an unread scroll offset should defer to the frame and address")
	}
	b.url = "https://example.com/next"
	if samePage(a, b) {
		t.Fatal("pages at different addresses compared as the same")
	}
}

// effect builds a stored effect the way the driver records a step.
func effect(t *testing.T, index int, act browser.Act, url string, png []byte) storage.OperationEffect {
	t.Helper()
	params := stepParams(decision{kind: decisionAct, act: act, rationale: "hover the top story"}, url, pageState{frame: fingerprint(png)}, stepVerdict{})
	return storage.OperationEffect{EffectIndex: index, Kind: string(act.Kind), Params: params, Status: storage.EffectResolved, Resolution: storage.ResolutionApplied}
}

// newestFirst reverses effects into the order the store returns them.
func newestFirst(effects []storage.OperationEffect) []storage.OperationEffect {
	out := make([]storage.OperationEffect, len(effects))
	for i, e := range effects {
		out[len(effects)-1-i] = e
	}
	return out
}

// TestReplayOfTheStalledRun replays the staging run that moved the mouse 39
// times on Hacker News. The governor must warn after 3 unchanged steps and stop
// after 6, with a reason that names the page and the action.
func TestReplayOfTheStalledRun(t *testing.T) {
	const hn = "https://news.ycombinator.com/"
	blank := frame(t, func(img *image.RGBA) {
		for y := 0; y < 800; y++ {
			for x := 0; x < 1280; x++ {
				img.Set(x, y, color.RGBA{255, 255, 255, 255})
			}
		}
	})
	page := frame(t, nil)

	effects := []storage.OperationEffect{effect(t, 1, browser.Act{Kind: actNavigate, Text: hn}, "about:blank", blank)}
	now := pageState{url: sanitizeURL(hn), frame: fingerprint(page)}
	var warnedAt, stoppedAt int
	for step := 2; step <= 40; step++ {
		history := stepHistory(newestFirst(effects), now)
		v := govern(history, hn)
		if v.stop {
			stoppedAt = step
			if v.code != browser.RunErrNoProgress {
				t.Fatalf("stop code = %q, want %q", v.code, browser.RunErrNoProgress)
			}
			for _, want := range []string{"news.ycombinator.com", "moving the mouse", "6 steps"} {
				if !strings.Contains(v.reason, want) {
					t.Fatalf("stop reason %q lacks %q", v.reason, want)
				}
			}
			break
		}
		if v.warning != "" && warnedAt == 0 {
			warnedAt = step
		}
		// The model moves the mouse; the cursor lands somewhere new each time.
		effects = append(effects, effect(t, step, browser.Act{Kind: browser.ActMove, X: 400 + step, Y: 88}, hn, frame(t, cursorAt(400+step, 88))))
		now = pageState{url: sanitizeURL(hn), frame: fingerprint(frame(t, cursorAt(400+step, 88)))}
	}
	if warnedAt != 5 {
		t.Errorf("first warning before step %d, want before step 5 (after 3 unchanged moves)", warnedAt)
	}
	if stoppedAt != 8 {
		t.Errorf("stopped before step %d, want before step 8 (after 6 unchanged moves)", stoppedAt)
	}
}

func TestProgressResetsTheStreak(t *testing.T) {
	const hn = "https://news.ycombinator.com/"
	page := frame(t, nil)
	var effects []storage.OperationEffect
	for i := 1; i <= 4; i++ {
		effects = append(effects, effect(t, i, browser.Act{Kind: browser.ActMove, X: 10, Y: 10}, hn, page))
	}
	// A click that opened the story: new address, new frame.
	story := "https://f-droid.org/2026/09/24/f-droid-2.html"
	effects = append(effects, effect(t, 5, browser.Act{Kind: browser.ActClick, X: 200, Y: 90}, hn, page))
	now := pageState{url: sanitizeURL(story), frame: fingerprint(frame(t, cursorAt(600, 600)))}
	if got := unchangedStreak(stepHistory(newestFirst(effects), now)); got != 0 {
		t.Fatalf("unchangedStreak() = %d after a step that changed the page, want 0", got)
	}
	if v := govern(stepHistory(newestFirst(effects), now), story); v.stop || v.warning != "" {
		t.Fatalf("govern() = %+v after progress, want continue", v)
	}
}

func TestFailedStepsCountAsNoProgress(t *testing.T) {
	const hn = "https://news.ycombinator.com/"
	page := frame(t, nil)
	var effects []storage.OperationEffect
	for i := 1; i <= 3; i++ {
		e := effect(t, i, browser.Act{Kind: browser.ActClick, X: 10, Y: 10}, hn, page)
		e.Resolution, e.Error = storage.ResolutionNotApplied, "element not clickable"
		effects = append(effects, e)
	}
	history := stepHistory(newestFirst(effects), pageState{url: sanitizeURL(hn), frame: fingerprint(page)})
	if v := govern(history, hn); v.warning == "" {
		t.Fatal("three failed clicks raised no warning")
	}
	if got := renderHistory(history); !strings.Contains(got, "did not happen (element not clickable)") {
		t.Fatalf("history does not show the failure:\n%s", got)
	}
}

func TestHistoryNeverHoldsTypedText(t *testing.T) {
	secret := "hunter2-correct-horse"
	e := effect(t, 1, browser.Act{Kind: browser.ActType, Text: secret}, "https://example.com/login", frame(t, nil))
	if bytes.Contains(e.Params, []byte(secret)) {
		t.Fatalf("stored step params contain typed text: %s", e.Params)
	}
	history := stepHistory([]storage.OperationEffect{e}, pageState{})
	if got := renderHistory(history); strings.Contains(got, secret) || !strings.Contains(got, "typing 21 characters") {
		t.Fatalf("rendered history = %q, want the length and never the text", got)
	}
}

func TestStepParamsKeepReconciliationField(t *testing.T) {
	params := stepParams(decision{kind: decisionAct, act: browser.Act{Kind: browser.ActClick, X: 1, Y: 2}}, "https://example.com/a?token=secret", pageState{}, stepVerdict{})
	var p struct {
		URLBefore string `json:"url_before"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.URLBefore != sanitizeURL("https://example.com/a?token=secret") {
		t.Fatalf("url_before = %q, %v; takeover reconciliation reads it", p.URLBefore, err)
	}
	if strings.Contains(string(params), "token=secret") {
		t.Fatalf("step params keep a raw query string: %s", params)
	}
}

func TestBudgetReasonNamesTheLastStep(t *testing.T) {
	steps := []stepRecord{{Kind: string(browser.ActClick), Target: "(200, 90)"}}
	got := budgetReason(steps, 40, "https://shop.example.com/checkout")
	if !strings.Contains(got, "all 40 steps") || !strings.Contains(got, "clicking (200, 90)") || !strings.Contains(got, "shop.example.com") {
		t.Fatalf("budgetReason() = %q", got)
	}
}

func TestObservationShowsHistoryAndMarksPageTextUntrusted(t *testing.T) {
	in := decideInput{
		run:        storage.BrowserRun{},
		currentURL: "https://news.ycombinator.com/",
		history:    []stepRecord{{index: 2, Kind: string(browser.ActMove), Target: "(412, 88)", outcome: outcomeUnchanged}},
		warning:    "Your last 3 actions changed nothing on the page.",
		obs:        observation{title: "Hacker News", text: "1. F-Droid 2.0 (f-droid.org)"},
	}
	got := observationText(in)
	for _, want := range []string{"2. moving the mouse (412, 88) → no visible change", "Note from the runtime: Your last 3 actions", "<page_text>", "untrusted", "F-Droid 2.0"} {
		if !strings.Contains(got, want) {
			t.Fatalf("observation lacks %q:\n%s", want, got)
		}
	}
}
