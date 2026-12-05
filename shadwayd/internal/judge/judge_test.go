package judge

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// fakeJudge answers with a fixed judgment or error and counts calls.
type fakeJudge struct {
	out   shadway.Judgment
	err   error
	calls atomic.Int32
}

func (f *fakeJudge) Judge(context.Context, shadway.JudgeRequest) (shadway.Judgment, error) {
	f.calls.Add(1)
	return f.out, f.err
}

func req(state string) shadway.JudgeRequest {
	return shadway.JudgeRequest{
		State: shadway.TextState(state),
		Questions: []shadway.Question{
			{ID: "effect_class", Kind: shadway.QuestionChoice, Prompt: "?", Options: []shadway.Option{{Name: "navigate"}, {Name: "pay"}}},
			{ID: "on_task", Kind: shadway.QuestionYesNo, Prompt: "?"},
		},
	}
}

func answer(choice string, conf, yes float64) shadway.Judgment {
	return shadway.Judgment{Source: shadway.JudgmentModel, Model: "m-1", Answers: []shadway.Answer{
		{QuestionID: "effect_class", Kind: shadway.QuestionChoice, Choice: choice, Confidence: conf},
		{QuestionID: "on_task", Kind: shadway.QuestionYesNo, Yes: yes},
	}}.Normalize()
}

func TestComposite(t *testing.T) {
	outage := errors.New("outage")
	cases := []struct {
		name         string
		primary      *fakeJudge
		fallback     *fakeJudge
		state        string
		wantErr      bool
		wantSource   shadway.JudgmentSource
		wantChoice   string
		wantFallback int32
	}{
		{"confident primary answers", &fakeJudge{out: answer("pay", 0.9, 0.95)}, &fakeJudge{out: answer("navigate", 0.9, 0.9)}, "Place order", false, shadway.JudgmentModel, "pay", 0},
		{"unsure primary falls back", &fakeJudge{out: answer("navigate", 0.3, 0.95)}, &fakeJudge{out: answer("pay", 0.8, 0.9)}, "Pagar", false, shadway.JudgmentFallback, "pay", 1},
		{"a usable yes/no is kept", &fakeJudge{out: answer("navigate", 0.9, 0.75)}, &fakeJudge{out: answer("pay", 0.8, 0.9)}, "Next", false, shadway.JudgmentModel, "navigate", 0},
		{"a coin-flip yes/no falls back", &fakeJudge{out: answer("navigate", 0.9, 0.55)}, &fakeJudge{out: answer("navigate", 0.8, 0.9)}, "Next", false, shadway.JudgmentFallback, "navigate", 1},
		{"primary error falls back", &fakeJudge{err: outage}, &fakeJudge{out: answer("pay", 0.8, 0.9)}, "Buy", false, shadway.JudgmentFallback, "pay", 1},
		{"non-English skips primary", &fakeJudge{out: answer("navigate", 0.99, 0.99)}, &fakeJudge{out: answer("pay", 0.8, 0.9)}, "支払う", false, shadway.JudgmentFallback, "pay", 1},
		{"unsure primary kept when fallback fails", &fakeJudge{out: answer("navigate", 0.3, 0.9)}, &fakeJudge{err: outage}, "Go", false, shadway.JudgmentModel, "navigate", 1},
		{"both fail", &fakeJudge{err: outage}, &fakeJudge{err: outage}, "Go", true, "", "", 1},
		{"no fallback, primary fails", &fakeJudge{err: outage}, nil, "Go", true, "", "", 0},
		{"no fallback, non-English", &fakeJudge{out: answer("navigate", 0.99, 0.99)}, nil, "支払う", true, "", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Composite{MinConfidence: 0.6, MinYesNoConfidence: 0.3}
			if tc.primary != nil {
				c.Primary = tc.primary
			}
			if tc.fallback != nil {
				c.Fallback = tc.fallback
			}
			got, err := c.Judge(context.Background(), req(tc.state))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.fallback != nil && tc.fallback.calls.Load() != tc.wantFallback {
				t.Fatalf("fallback calls = %d, want %d", tc.fallback.calls.Load(), tc.wantFallback)
			}
			if tc.wantErr {
				return
			}
			a, _ := got.Answer("effect_class")
			if got.Source != tc.wantSource || a.Choice != tc.wantChoice {
				t.Fatalf("judgment = %s/%s, want %s/%s", got.Source, a.Choice, tc.wantSource, tc.wantChoice)
			}
		})
	}
}

func TestCompositeNotConfigured(t *testing.T) {
	var c *Composite
	if _, err := c.Judge(context.Background(), req("x")); !errors.Is(err, shadway.ErrJudgeNotConfigured) {
		t.Fatalf("nil composite err = %v", err)
	}
	if _, err := (&Composite{}).Judge(context.Background(), req("x")); !errors.Is(err, shadway.ErrJudgeNotConfigured) {
		t.Fatalf("empty composite err = %v", err)
	}
}

// TestAskAlwaysRecords proves every outcome becomes a recordable judgment: a
// failure is data the decision table reads (and asks on), never a lost error.
func TestAskAlwaysRecords(t *testing.T) {
	cases := []struct {
		name    string
		j       shadway.Judge
		failure string
	}{
		{"nil judge", nil, FailureNotConfigured},
		{"not configured", &Composite{}, FailureNotConfigured},
		{"error", &fakeJudge{err: errors.New("boom")}, FailureUnavailable},
		{"answer", &fakeJudge{out: answer("pay", 0.9, 0.9)}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Ask(context.Background(), tc.j, req("x")); got.Failure != tc.failure {
				t.Fatalf("failure = %q, want %q", got.Failure, tc.failure)
			}
		})
	}
}

func TestEnglish(t *testing.T) {
	cases := []struct {
		state string
		want  bool
	}{
		{`{"element":{"name":"Place order"}}`, true},
		{`{"element":{"name":"注文を確定する"}}`, false},
		{`{"element":{"name":"Оплатить"}}`, false},
		{`{"element":{"name":"Café menu"}}`, true},
		{`{}`, true},
		{`not json`, false},
	}
	for _, tc := range cases {
		if got := English(json.RawMessage(tc.state)); got != tc.want {
			t.Errorf("English(%s) = %v, want %v", tc.state, got, tc.want)
		}
	}
}

func TestAdmitted(t *testing.T) {
	inner := &fakeJudge{out: answer("pay", 0.9, 0.9)}
	var observed []error
	observe := func(_ context.Context, r modeldriver.Request, err error) {
		if r.Model != "typesafe/jev-latest" {
			t.Errorf("observed model = %q", r.Model)
		}
		observed = append(observed, err)
	}
	deferAll := func(context.Context, modeldriver.Request) (time.Duration, string, error) {
		return time.Second, "provider_rate_limited", nil
	}
	j := Admitted(inner, "typesafe/jev-latest", deferAll, observe)
	_, err := j.Judge(context.Background(), req("x"))
	if modeldriver.ClassOf(err) != modeldriver.ClassRateLimited || inner.calls.Load() != 0 || len(observed) != 0 {
		t.Fatalf("deferred call: err=%v calls=%d observed=%d", err, inner.calls.Load(), len(observed))
	}

	admitAll := func(context.Context, modeldriver.Request) (time.Duration, string, error) { return 0, "", nil }
	j = Admitted(inner, "typesafe/jev-latest", admitAll, observe)
	if _, err := j.Judge(context.Background(), req("x")); err != nil || inner.calls.Load() != 1 || len(observed) != 1 {
		t.Fatalf("admitted call: err=%v calls=%d observed=%d", err, inner.calls.Load(), len(observed))
	}
}

func TestCached(t *testing.T) {
	now := time.Unix(0, 0)
	clock := func() time.Time { return now }
	inner := &fakeJudge{out: answer("pay", 0.9, 0.9)}
	c := NewCached(inner, "jev-latest", 2, time.Hour, clock)

	ctx := context.Background()
	for range 3 {
		if _, err := c.Judge(ctx, req("a")); err != nil {
			t.Fatal(err)
		}
	}
	if inner.calls.Load() != 1 {
		t.Fatalf("calls after 3 identical asks = %d, want 1", inner.calls.Load())
	}
	_, _ = c.Judge(ctx, req("b"))
	_, _ = c.Judge(ctx, req("c")) // evicts "a"
	_, _ = c.Judge(ctx, req("a"))
	if inner.calls.Load() != 4 {
		t.Fatalf("calls after eviction = %d, want 4", inner.calls.Load())
	}
	now = now.Add(2 * time.Hour)
	_, _ = c.Judge(ctx, req("a"))
	if inner.calls.Load() != 5 {
		t.Fatalf("calls after expiry = %d, want 5", inner.calls.Load())
	}

	failing := &fakeJudge{err: errors.New("boom")}
	fc := NewCached(failing, "jev-latest", 2, time.Hour, clock)
	_, _ = fc.Judge(ctx, req("a"))
	_, _ = fc.Judge(ctx, req("a"))
	if failing.calls.Load() != 2 {
		t.Fatalf("a failure was cached: calls = %d", failing.calls.Load())
	}

	if CacheKey("jev-1", req("a")) == CacheKey("jev-2", req("a")) {
		t.Fatal("cache key ignores the model")
	}
}

// fakeDriver returns a canned completion and records the request.
type fakeDriver struct {
	comp modeldriver.Completion
	err  error
	got  modeldriver.Request
}

func (f *fakeDriver) Plan(_ context.Context, r modeldriver.Request) (modeldriver.Completion, error) {
	f.got = r
	return f.comp, f.err
}

func TestModelJudge(t *testing.T) {
	good := `{"effect_class":{"answer":"pay","confidence":0.97},"on_task":{"probability_yes":0.8}}`
	cases := []struct {
		name     string
		input    string
		tool     string
		wantErr  bool
		wantConf float64
	}{
		{"answers are decoded and self-confidence capped", good, answerTool, false, maxSelfReportedConfidence},
		{"wrong tool", good, "other", true, 0},
		{"choice outside the enum", `{"effect_class":{"answer":"delete","confidence":0.9},"on_task":{"probability_yes":0.8}}`, answerTool, true, 0},
		{"missing answer", `{"effect_class":{"answer":"pay","confidence":0.9}}`, answerTool, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDriver{comp: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{{Name: tc.tool, Input: json.RawMessage(tc.input)}}}}
			reg := modeldriver.NewRegistry()
			reg.Register("anthropic", d)
			j := &ModelJudge{Registry: reg, Model: "anthropic/fallback"}
			got, err := j.Judge(context.Background(), req("Place order"))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !d.got.RequireTool || len(d.got.Tools) != 1 || d.got.Model != "fallback" {
				t.Fatalf("request not forced to the one answer tool: %+v", d.got)
			}
			var schema map[string]any
			if err := json.Unmarshal(d.got.Tools[0].InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			props, _ := schema["properties"].(map[string]any)
			ec, _ := props["effect_class"].(map[string]any)
			inner, _ := ec["properties"].(map[string]any)
			ans, _ := inner["answer"].(map[string]any)
			if enum, _ := ans["enum"].([]any); len(enum) != 2 {
				t.Fatalf("answer schema is not enum-constrained: %v", ans)
			}
			if tc.wantErr {
				return
			}
			a, _ := got.Answer("effect_class")
			if a.Choice != "pay" || a.Confidence != tc.wantConf || got.Source != shadway.JudgmentFallback {
				t.Fatalf("answer = %+v source %s", a, got.Source)
			}
		})
	}
}

// sequenceDriver returns its completions in order, one per call.
type sequenceDriver struct {
	comps []modeldriver.Completion
	calls int
}

func (s *sequenceDriver) Plan(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	c := s.comps[min(s.calls, len(s.comps)-1)]
	s.calls++
	return c, nil
}

// TestModelJudgeRetriesAMalformedReply proves one reply that skips the answer
// tool is retried rather than recorded as a failure, which would ask a person;
// two in a row still fail.
func TestModelJudgeRetriesAMalformedReply(t *testing.T) {
	good := modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{{Name: answerTool,
		Input: json.RawMessage(`{"effect_class":{"answer":"pay","confidence":0.97},"on_task":{"probability_yes":0.8}}`)}}}
	prose := modeldriver.Completion{Text: "The answer is pay."}
	cases := []struct {
		name      string
		comps     []modeldriver.Completion
		wantErr   bool
		wantCalls int
	}{
		{name: "first reply good", comps: []modeldriver.Completion{good}, wantCalls: 1},
		{name: "retry recovers", comps: []modeldriver.Completion{prose, good}, wantCalls: 2},
		{name: "two malformed fail", comps: []modeldriver.Completion{prose, prose}, wantErr: true, wantCalls: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &sequenceDriver{comps: tc.comps}
			reg := modeldriver.NewRegistry()
			reg.Register("anthropic", d)
			_, err := (&ModelJudge{Registry: reg, Model: "anthropic/fallback"}).Judge(context.Background(), req("Place order"))
			if (err != nil) != tc.wantErr || d.calls != tc.wantCalls {
				t.Fatalf("err = %v, calls = %d; want err %v, calls %d", err, d.calls, tc.wantErr, tc.wantCalls)
			}
		})
	}
}
