package browserbind

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// scriptedDriver returns a scripted sequence of tool calls, one per Plan call,
// so a test choreographs the browser reasoner turn by turn.
type scriptedDriver struct {
	mu    sync.Mutex
	calls []modeldriver.Completion
	i     int
	seen  int
	reqs  []modeldriver.Request
}

func (d *scriptedDriver) Plan(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen++
	d.reqs = append(d.reqs, req)
	if d.i >= len(d.calls) {
		// Default to done once the script runs out, so a loop cannot spin.
		return toolCall("done", map[string]any{"summary": "script exhausted"}), nil
	}
	c := d.calls[d.i]
	d.i++
	return c, nil
}

func (d *scriptedDriver) plans() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seen
}

func (d *scriptedDriver) requests() []modeldriver.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]modeldriver.Request(nil), d.reqs...)
}

func (d *scriptedDriver) SupportsFeature(string, modeldriver.Feature) bool { return true }

func toolCall(name string, args map[string]any) modeldriver.Completion {
	raw, _ := json.Marshal(args)
	return modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls:  []modeldriver.ToolCall{{ID: "t", Name: name, Input: raw}},
	}
}

func scriptedReasoner(t *testing.T, calls ...modeldriver.Completion) (*reasoner, *scriptedDriver) {
	t.Helper()
	reg := modeldriver.NewRegistry()
	drv := &scriptedDriver{calls: calls}
	reg.Register("test", drv)
	return newReasoner(reg), drv
}

func TestReasonerParsesToolCalls(t *testing.T) {
	r, _ := scriptedReasoner(t, toolCall("click", map[string]any{"x": 10, "y": 20}))
	dec, err := r.Decide(context.Background(), decideInput{
		run: newRunView("test/m"),
		obs: observation{screenshot: browser.Screenshot{PNG: []byte("frame")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec.kind != decisionAct || dec.act.Kind != browser.ActClick || dec.act.X != 10 || dec.act.Y != 20 {
		t.Fatalf("decision = %+v, want a click at 10,20", dec)
	}
}

func TestReasonerProtocolViolation(t *testing.T) {
	r, _ := scriptedReasoner(t, modeldriver.Completion{StopReason: modeldriver.StopEndTurn})
	dec, err := r.Decide(context.Background(), decideInput{run: newRunView("test/m"), obs: observation{screenshot: browser.Screenshot{PNG: []byte("f")}}})
	if err != nil {
		t.Fatal(err)
	}
	if dec.kind != decisionProtocol {
		t.Fatalf("decision = %+v, want a protocol violation", dec)
	}
}

func TestNavigateExpandsToAddressBarMacro(t *testing.T) {
	acts := expandAct(browser.Act{Kind: actNavigate, Text: "https://example.com"})
	if len(acts) != 3 || acts[0].Kind != browser.ActKey || acts[1].Kind != browser.ActType || acts[2].Kind != browser.ActKey {
		t.Fatalf("navigate macro = %+v, want key/type/key", acts)
	}
	if acts[1].Text != "https://example.com" {
		t.Errorf("macro typed %q", acts[1].Text)
	}
}

func TestRedactActHidesTypedText(t *testing.T) {
	raw := redactAct(browser.Act{Kind: browser.ActType, Text: "employee@corp.example secret"})
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	text, ok := m["text"].(map[string]any)
	if !ok {
		t.Fatalf("typed text should be a redaction record, got %v", m["text"])
	}
	if _, hasHash := text["sha256"]; !hasHash {
		t.Error("redaction should carry a hash")
	}
	// The raw value never appears anywhere in the serialized form.
	if bytesContains(raw, "secret") {
		t.Error("raw typed text leaked into the step record")
	}
	if text["class"] != "email_like" {
		t.Errorf("class = %v, want email_like", text["class"])
	}
}

func TestSanitizeURLStripsQuery(t *testing.T) {
	got := sanitizeURL("https://portal.example.com/orders?token=abc#frag")
	if got != "https://portal.example.com/orders" {
		t.Errorf("sanitized = %q", got)
	}
}

func TestHostAllowed(t *testing.T) {
	domains := []string{"example.com"}
	cases := map[string]bool{
		"https://example.com/x":      true,
		"https://app.example.com/y":  true,
		"https://evil.example.net/z": false,
		"https://evilexample.com":    false,
	}
	for url, want := range cases {
		if got := hostAllowed(url, domains); got != want {
			t.Errorf("hostAllowed(%q) = %v, want %v", url, got, want)
		}
	}
	// No allowlist admits anything.
	if !hostAllowed("https://anywhere.example", nil) {
		t.Error("empty allowlist should admit any host")
	}
}

func TestReconcileVerdict(t *testing.T) {
	r, _ := scriptedReasoner(t)
	// A URL that moved is evidence the action applied.
	applied := r.Reconcile(context.Background(), reconcileInput{
		step:       browserStep("https://example.com/a"),
		currentURL: "https://example.com/b",
	})
	if applied != "applied" {
		t.Errorf("moved URL verdict = %q, want applied", applied)
	}
	// A URL that did not move is genuinely unknown — never falsely applied.
	unknown := r.Reconcile(context.Background(), reconcileInput{
		step:       browserStep("https://example.com/a"),
		currentURL: "https://example.com/a",
	})
	if unknown != "unknown" {
		t.Errorf("unchanged URL verdict = %q, want unknown", unknown)
	}
}

// --- helpers ------------------------------------------------------------------

func newRunView(model string) storage.BrowserRun {
	return storage.BrowserRun{
		Model: model, Objective: "check the portal",
		MaxSteps: 40, ViewportWidth: 1280, ViewportHeight: 800,
	}
}

func browserStep(urlBefore string) storage.BrowserRunStep {
	return storage.BrowserRunStep{StepIndex: 0, URLBefore: urlBefore}
}

func bytesContains(b []byte, s string) bool {
	return bytes.Contains(b, []byte(s))
}
