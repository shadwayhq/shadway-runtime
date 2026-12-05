package planner_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/planner"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// captureDriver records the request and returns a scripted completion.
type captureDriver struct {
	seen modeldriver.Request
	out  modeldriver.Completion
}

func (d *captureDriver) Plan(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	d.seen = req
	return d.out, nil
}

// staticTools serves one model and tool set regardless of the prompt.
type staticTools struct {
	model string
	tools []modeldriver.Tool
}

func (s staticTools) ToolsFor(_ context.Context, _ shadway.Prompt) (string, []modeldriver.Tool, error) {
	return s.model, s.tools, nil
}

func newPlanner(t *testing.T, driver modeldriver.Driver, model string, tools []modeldriver.Tool) *planner.Planner {
	t.Helper()
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", driver)
	p, err := planner.New(reg, staticTools{model: model, tools: tools}, planner.Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func plan(t *testing.T, driver *captureDriver) agent.Plan {
	t.Helper()
	p := newPlanner(t, driver, "anthropic/claude-sonnet-4-5",
		[]modeldriver.Tool{{Name: "email.send"}})
	pl, err := p.Plan(context.Background(), shadway.Prompt{
		System:   "be careful",
		Messages: []shadway.Message{{Role: "user", Content: "collect the invoice"}},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return pl
}

// ctxDriver records the context it was called with, so a test can assert what
// the planner attached before the model call.
type ctxDriver struct {
	seen context.Context
	out  modeldriver.Completion
}

func (d *ctxDriver) Plan(ctx context.Context, _ modeldriver.Request) (modeldriver.Completion, error) {
	d.seen = ctx
	return d.out, nil
}

// TestPlanThreadsAdmissionIdentity proves the planner attaches the task's tenant
// identity to the model call's context, read from the prompt metadata the
// compilers stamp. This is what lets the admission decorator charge the per-org
// compute rate; without it a fail-closed decorator would refuse the call.
func TestPlanThreadsAdmissionIdentity(t *testing.T) {
	d := &ctxDriver{}
	p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", nil)
	_, err := p.Plan(context.Background(), shadway.Prompt{
		Messages: []shadway.Message{{Role: "user", Content: "go"}},
		Meta: map[string]string{
			planner.MetaTaskID:      "task_abc",
			agent.MetaOrgID:         "org_acme",
			agent.MetaMode:          "live",
			"wake":                  "7",
			shadway.MetaPlanAttempt: "2",
		},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	id, ok := admission.IdentityFrom(d.seen)
	if !ok {
		t.Fatal("the model call carried no admission identity")
	}
	if id.OrgID != "org_acme" || id.Mode != "live" {
		t.Errorf("tenancy not threaded: got org %q mode %q", id.OrgID, id.Mode)
	}
	if id.OperationID != "inference:task_abc:planner:7" {
		t.Errorf("operation id must name the task, purpose and wake, got %q", id.OperationID)
	}
	if id.Attempt != 2 {
		t.Errorf("attempt must come from the loop stamp, got %d", id.Attempt)
	}
}

// TestPlanRefusesTruncatedCompletion pins the one rule that keeps a half-written
// plan from executing: a completion that hit its budget is flagged, never parsed,
// and still accounted for.
func TestPlanRefusesTruncatedCompletion(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopMaxTokens,
		// A partial tool call that would have been an action had it been parsed.
		ToolCalls: []modeldriver.ToolCall{{Name: "email.send", Input: json.RawMessage(`{"to":"a@b.com"}`)}},
		Usage:     &modeldriver.Usage{InputTokens: 900, OutputTokens: 4096},
	}}
	pl := plan(t, d)
	if !pl.Truncated {
		t.Fatal("a max_tokens completion must come back Truncated")
	}
	if len(pl.Actions) != 0 || pl.Next.Kind != "" {
		t.Errorf("a truncated plan must carry nothing to act on, got actions %v next %+v", pl.Actions, pl.Next)
	}
	if pl.Inference == nil || !pl.Inference.Truncated || pl.Inference.OutputTokens != 4096 {
		t.Errorf("the discarded call must still be metered, got %+v", pl.Inference)
	}
}

// TestPlanWidensBudgetPerAttempt proves the retry contract with the loop: the
// attempt stamp alone decides the budget, doubling to a ceiling, so a replayed
// step asks for exactly what it asked for the first time.
func TestPlanWidensBudgetPerAttempt(t *testing.T) {
	cases := map[string]struct {
		attempt string
		want    int
	}{
		"first attempt uses the base":    {attempt: "0", want: planner.DefaultMaxTokens},
		"absent stamp is the first":      {attempt: "", want: planner.DefaultMaxTokens},
		"malformed stamp is the first":   {attempt: "x", want: planner.DefaultMaxTokens},
		"second attempt doubles":         {attempt: "1", want: 2 * planner.DefaultMaxTokens},
		"third attempt doubles again":    {attempt: "2", want: 4 * planner.DefaultMaxTokens},
		"never exceeds the ceiling":      {attempt: "10", want: planner.DefaultMaxTokensCeiling},
		"ceiling reached exactly once":   {attempt: "3", want: planner.DefaultMaxTokensCeiling},
		"negative stamp reads as first":  {attempt: "-1", want: planner.DefaultMaxTokens},
		"one past ceiling stays clamped": {attempt: "4", want: planner.DefaultMaxTokensCeiling},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
			p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", nil)
			meta := map[string]string{}
			if tc.attempt != "" {
				meta[shadway.MetaPlanAttempt] = tc.attempt
			}
			if _, err := p.Plan(context.Background(), shadway.Prompt{
				Messages: []shadway.Message{{Role: "user", Content: "x"}}, Meta: meta,
			}); err != nil {
				t.Fatal(err)
			}
			if d.seen.MaxTokens != tc.want {
				t.Errorf("attempt %q asked for %d tokens, want %d", tc.attempt, d.seen.MaxTokens, tc.want)
			}
		})
	}
}

func TestPlanCarriesSessionAndMetersInference(t *testing.T) {
	cost := int64(17_200_000)
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopEndTurn,
		Model:      "claude-sonnet-4-5-20260801",
		Provider:   "Anthropic",
		RequestID:  "msg_1",
		Usage:      &modeldriver.Usage{InputTokens: 10, OutputTokens: 2, CostNanoUSD: &cost},
	}}
	p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", nil)
	pl, err := p.Plan(context.Background(), shadway.Prompt{
		Messages: []shadway.Message{{Role: "user", Content: "x"}},
		Meta:     map[string]string{planner.MetaSessionID: "tsk_42"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.seen.SessionID != "tsk_42" {
		t.Errorf("session id = %q, want the stamped task id", d.seen.SessionID)
	}
	inf := pl.Inference
	if inf == nil {
		t.Fatal("a metered completion must yield an inference record")
	}
	if inf.Purpose != shadway.InferencePlanner || inf.RequestedModel != "anthropic/claude-sonnet-4-5" {
		t.Errorf("purpose/requested = %q/%q", inf.Purpose, inf.RequestedModel)
	}
	if inf.Model != "claude-sonnet-4-5-20260801" || inf.Provider != "Anthropic" || inf.RequestID != "msg_1" {
		t.Errorf("provenance = %+v", inf)
	}
	if inf.InputTokens != 10 || inf.OutputTokens != 2 || inf.CostNanoUSD == nil || *inf.CostNanoUSD != cost {
		t.Errorf("usage = %+v", inf)
	}
	if inf.MaxTokens != planner.DefaultMaxTokens || inf.Truncated {
		t.Errorf("budget = %d truncated %v", inf.MaxTokens, inf.Truncated)
	}
}

// TestPlanStripsBasisSidecar proves the __shadway sidecar is pulled out of an
// action's params into the typed Basis/IssueID/Cites fields, leaving the
// business params the channel sees untouched.
func TestPlanStripsBasisSidecar(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopEndTurn,
		ToolCalls: []modeldriver.ToolCall{{
			Name:  "email.send",
			Input: json.RawMessage(`{"to":"a@b.com","__shadway":{"basis":["asr_1"],"issue_id":"iss_1","cite":[{"artifact_id":"art_1","locator":{"whole_document":true}}]}}`),
		}},
	}}
	pl := plan(t, d)
	if len(pl.Actions) != 1 {
		t.Fatalf("actions = %d, want 1", len(pl.Actions))
	}
	a := pl.Actions[0]
	if _, ok := a.Params["__shadway"]; ok {
		t.Error("sidecar leaked into the business params")
	}
	if a.Params["to"] != "a@b.com" {
		t.Errorf("business param lost: %v", a.Params)
	}
	if len(a.Basis) != 1 || a.Basis[0] != "asr_1" {
		t.Errorf("basis = %v, want [asr_1]", a.Basis)
	}
	if a.IssueID != "iss_1" {
		t.Errorf("issue id = %q, want iss_1", a.IssueID)
	}
	if len(a.Cites) != 1 || a.Cites[0].ArtifactID != "art_1" || !a.Cites[0].Locator.WholeDocument {
		t.Errorf("cites = %+v", a.Cites)
	}
}

// TestPlanStampsInferenceSecurity proves the prompt's confidentiality boundary
// is stamped onto every action the inference produced, so the runtime can taint
// an outward send by what the model saw.
func TestPlanStampsInferenceSecurity(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopEndTurn,
		ToolCalls:  []modeldriver.ToolCall{{Name: "email.send", Input: json.RawMessage(`{"to":"a@b.com"}`)}},
	}}
	p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", []modeldriver.Tool{{Name: "email.send"}})
	pl, err := p.Plan(context.Background(), shadway.Prompt{
		Messages: []shadway.Message{{Role: "user", Content: "x"}},
		Security: shadway.InferenceSecurity{Classification: "restricted", Audience: []string{"example.gov"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.Actions) != 1 {
		t.Fatalf("actions = %d, want 1", len(pl.Actions))
	}
	if got := pl.Actions[0].InferenceSecurity; got.Classification != "restricted" || len(got.Audience) != 1 {
		t.Errorf("inference security = %+v, want the prompt's restricted boundary", got)
	}
}

// failingDriver returns a scripted error.
type failingDriver struct{ err error }

func (d failingDriver) Plan(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	return modeldriver.Completion{}, d.err
}

// TestPlanClassifiesDriverFailures pins the seam the loop's policy rests on: a
// classified driver error becomes a shadway.InferenceError with the same
// class, provider, and retry hint; an unclassified error passes through.
func TestPlanClassifiesDriverFailures(t *testing.T) {
	billing := modeldriver.NewError("openrouter", modeldriver.ClassBilling, 402, "payment_required", "Insufficient credits", nil)
	rate := modeldriver.NewError("openrouter", modeldriver.ClassRateLimited, 429, "rate_limit_exceeded", "slow down", nil)
	rate.RetryAfter = 7 * time.Second
	cases := map[string]struct {
		err       error
		wantClass shadway.InferenceErrorClass
		wantRetry time.Duration
		plain     bool
	}{
		"billing":            {err: billing, wantClass: shadway.InferenceBilling},
		"rate limited":       {err: rate, wantClass: shadway.InferenceRateLimited, wantRetry: 7 * time.Second},
		"malformed response": {err: modeldriver.NewError("openrouter", modeldriver.ClassMalformedResponse, 0, "malformed_response", "nameless tool call", nil), wantClass: shadway.InferenceMalformedResponse},
		"unclassified error": {err: errors.New("boom"), plain: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newPlanner(t, failingDriver{err: tc.err}, "anthropic/claude-sonnet-4-5", nil)
			_, err := p.Plan(context.Background(), shadway.Prompt{Messages: []shadway.Message{{Role: "user", Content: "x"}}})
			if err == nil {
				t.Fatal("want error")
			}
			var ie *shadway.InferenceError
			if tc.plain {
				if errors.As(err, &ie) {
					t.Fatalf("an unclassified error must not become an InferenceError: %v", err)
				}
				return
			}
			if !errors.As(err, &ie) {
				t.Fatalf("want *shadway.InferenceError, got %v", err)
			}
			if ie.Class != tc.wantClass || ie.Provider != "openrouter" || ie.RetryAfter != tc.wantRetry {
				t.Errorf("inference error = %+v", ie)
			}
			if !errors.Is(err, tc.err) {
				t.Error("the driver error must remain reachable through Unwrap")
			}
		})
	}
}

// TestPlanRetainsProseForAuditOnly proves the model's words reach the
// inference record, bounded, while the plan itself is built from tool calls
// alone — prose never becomes an action or a directive.
func TestPlanRetainsProseForAuditOnly(t *testing.T) {
	long := strings.Repeat("x", shadway.MaxInferenceProseBytes+100)
	d := &captureDriver{out: modeldriver.Completion{
		Text:       "Sending the email now. finish",
		Reasoning:  long,
		StopReason: modeldriver.StopEndTurn,
	}}
	pl := plan(t, d)
	if len(pl.Actions) != 0 || pl.Next.Kind != agent.DirectiveContinue {
		t.Errorf("prose must not become a plan: %+v", pl)
	}
	if pl.Inference == nil || pl.Inference.Text != "Sending the email now. finish" {
		t.Errorf("text should be retained verbatim, got %+v", pl.Inference)
	}
	if len(pl.Inference.Reasoning) > shadway.MaxInferenceProseBytes+len("…[truncated]") || !strings.HasSuffix(pl.Inference.Reasoning, "…[truncated]") {
		t.Errorf("reasoning should be clipped and marked, got len %d", len(pl.Inference.Reasoning))
	}
}

// TestPlanNoteUpdatesScratchpadWithoutTakingTheDirective proves a note is
// neither an action nor a directive: it sets Working, leaves the action list
// and the single directive slot untouched, and the last note wins.
func TestPlanNoteUpdatesScratchpadWithoutTakingTheDirective(t *testing.T) {
	pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "note", Input: json.RawMessage(`{"summary":"Checking the network first."}`)},
		{Name: "email.send", Input: json.RawMessage(`{"to":"a@b.com"}`)},
		{Name: "note", Input: json.RawMessage(`{"summary":"Sent it; now confirming delivery.","waiting_on":"the delivery receipt"}`)},
		{Name: "finish", Input: json.RawMessage(`{"success":true,"summary":"done"}`)},
	}}})
	if pl.Working == nil || pl.Working.Plan != "Sent it; now confirming delivery." || pl.Working.AwaitingNote != "the delivery receipt" {
		t.Errorf("working = %+v, want the last note", pl.Working)
	}
	if len(pl.Actions) != 1 || pl.Actions[0].Name != "email.send" {
		t.Errorf("actions = %+v", pl.Actions)
	}
	if pl.Next.Kind != agent.DirectiveDone {
		t.Errorf("a note must not consume the directive slot; next = %+v", pl.Next)
	}
}

func TestPlanNoteRequiresASummary(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "note", Input: json.RawMessage(`{"summary":"   "}`)},
	}}}
	p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", nil)
	pl, err := p.Plan(context.Background(), shadway.Prompt{Messages: []shadway.Message{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !pl.InvalidResponse || pl.Working != nil || pl.Inference == nil {
		t.Error("an empty note must be refused while retaining its inference account")
	}
}

func TestPlanFallsBackToRequestedModelWhenVendorEchoesNone(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
	pl := plan(t, d)
	if pl.Inference == nil || pl.Inference.Model != "claude-sonnet-4-5" {
		t.Errorf("model should fall back to the bare id asked for, got %+v", pl.Inference)
	}
}

func TestPlanBuildsRequestWithCapabilityAndControlTools(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
	plan(t, d)

	if d.seen.Model != "claude-sonnet-4-5" {
		t.Errorf("driver saw model %q, want the bare vendor id", d.seen.Model)
	}
	if d.seen.System != "be careful" || len(d.seen.Messages) != 1 {
		t.Errorf("request context = %+v", d.seen)
	}
	names := map[string]bool{}
	for _, tool := range d.seen.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"email.send", "finish", "sleep", "wait_for_event", "request_input"} {
		if !names[want] {
			t.Errorf("request tools missing %q; got %v", want, names)
		}
	}
}

func TestPlanAdvertisesSidecarOnCapabilityToolsOnly(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
	// A capability tool with a real input schema and its own property, so the test
	// proves the sidecar is added alongside the existing contract, not in place of it.
	capTool := modeldriver.Tool{
		Name:        "email.send",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"}}}`),
	}
	p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", []modeldriver.Tool{capTool})
	// The sidecar is advertised only when the case has evidence to cite, so the
	// prompt carries the evidence-count signal the compiler sets once the resolver
	// has produced some.
	if _, err := p.Plan(context.Background(), shadway.Prompt{
		Messages: []shadway.Message{{Role: "user", Content: "send it"}},
		Meta:     map[string]string{agent.SignalEvidenceCount: "3"},
	}); err != nil {
		t.Fatalf("Plan: %v", err)
	}

	schemas := map[string]json.RawMessage{}
	for _, tool := range d.seen.Tools {
		schemas[tool.Name] = tool.InputSchema
	}

	// The capability tool advertises the sidecar and keeps its own property.
	props := propertiesOf(t, schemas["email.send"])
	if _, ok := props["__shadway"]; !ok {
		t.Errorf("capability tool missing __shadway property; got %v", keys(props))
	}
	if _, ok := props["to"]; !ok {
		t.Errorf("advertising the sidecar dropped the tool's own property; got %v", keys(props))
	}
	// The sidecar carries the three grounding fields the requirements layer reads.
	sidecar := propertiesOf(t, props["__shadway"])
	for _, want := range []string{"basis", "issue_id", "cite"} {
		if _, ok := sidecar[want]; !ok {
			t.Errorf("sidecar missing %q field; got %v", want, keys(sidecar))
		}
	}

	// Control tools carry no basis, so they are never annotated.
	for _, name := range []string{"finish", "sleep", "wait_for_event", "request_input"} {
		if _, ok := propertiesOf(t, schemas[name])["__shadway"]; ok {
			t.Errorf("control tool %q must not advertise the sidecar", name)
		}
	}
}

// TestPlanOmitsSidecarWithoutEvidence is the regression guard: a task with no
// resolved evidence must see its capability tools EXACTLY as they are, with no
// grounding sidecar injected. Advertising it unconditionally pressured the model
// into narrating consequential actions instead of calling them, so the send never
// reached the gateway.
func TestPlanOmitsSidecarWithoutEvidence(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
	capTool := modeldriver.Tool{
		Name:        "email.send",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"}}}`),
	}
	p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", []modeldriver.Tool{capTool})
	// No evidence signal on the prompt — the case has nothing to ground against.
	if _, err := p.Plan(context.Background(), shadway.Prompt{
		Messages: []shadway.Message{{Role: "user", Content: "send it"}},
	}); err != nil {
		t.Fatalf("Plan: %v", err)
	}

	var seen modeldriver.Tool
	for _, tool := range d.seen.Tools {
		if tool.Name == "email.send" {
			seen = tool
		}
	}
	if _, ok := propertiesOf(t, seen.InputSchema)["__shadway"]; ok {
		t.Errorf("a task with no evidence must not see the sidecar; schema = %s", seen.InputSchema)
	}
	// The schema is unchanged from what the tool source supplied.
	if string(seen.InputSchema) != `{"type":"object","properties":{"to":{"type":"string"}}}` {
		t.Errorf("capability schema was altered without evidence: %s", seen.InputSchema)
	}
}

// propertiesOf decodes a JSON Schema object and returns its properties map, or an
// empty map when the schema has none (a control tool with no input, say).
func propertiesOf(t *testing.T, schema json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	if len(schema) == 0 {
		return nil
	}
	var obj struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(schema, &obj); err != nil {
		t.Fatalf("decode schema %s: %v", schema, err)
	}
	return obj.Properties
}

func keys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestPlanParsesActions(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls: []modeldriver.ToolCall{
			{ID: "1", Name: "email.send", Input: json.RawMessage(`{"to":"a@b.com","amount_minor":500}`)},
		},
	}}
	pl := plan(t, d)
	if len(pl.Actions) != 1 || pl.Actions[0].Name != "email.send" {
		t.Fatalf("actions = %+v", pl.Actions)
	}
	if pl.Actions[0].Params["to"] != "a@b.com" {
		t.Errorf("params = %+v", pl.Actions[0].Params)
	}
	// No control tool → continue to the next wake.
	if pl.Next.Kind != agent.DirectiveContinue {
		t.Errorf("next = %v, want continue", pl.Next.Kind)
	}
}

func TestPlanFinishSuccessAndFailure(t *testing.T) {
	done := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "finish", Input: json.RawMessage(`{"success":true,"summary":"paid"}`)},
	}}})
	if done.Next.Kind != agent.DirectiveDone || done.Next.Summary != "paid" {
		t.Errorf("success finish = %+v", done.Next)
	}

	failed := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "finish", Input: json.RawMessage(`{"success":false,"summary":"account gone"}`)},
	}}})
	if failed.Next.Kind != agent.DirectiveFail || failed.Next.Summary != "account gone" {
		t.Errorf("failure finish = %+v", failed.Next)
	}
}

func TestPlanSleepAndWait(t *testing.T) {
	sleep := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "sleep", Input: json.RawMessage(`{"seconds":90}`)},
	}}})
	if sleep.Next.Kind != agent.DirectiveSleep || sleep.Next.After != 90*time.Second {
		t.Errorf("sleep = %+v", sleep.Next)
	}

	wait := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "wait_for_event", Input: json.RawMessage(`{"timeout_seconds":3600}`)},
	}}})
	if wait.Next.Kind != agent.DirectiveAwait || wait.Next.Timeout != time.Hour {
		t.Errorf("wait = %+v", wait.Next)
	}
}

func TestPlanRequestInput(t *testing.T) {
	pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "request_input", Input: json.RawMessage(
			`{"prompt":"enter the code","fields":[{"name":"otp","label":"One-time code","kind":"code"}]}`)},
	}}})
	if pl.Next.Kind != agent.DirectiveRequestInput || pl.Next.Input == nil {
		t.Fatalf("next = %+v", pl.Next)
	}
	if pl.Next.Input.Prompt != "enter the code" || len(pl.Next.Input.Fields) != 1 {
		t.Errorf("input request = %+v", pl.Next.Input)
	}
	if pl.Next.Input.Fields[0].Kind != agent.InputCode {
		t.Errorf("field kind = %v, want code", pl.Next.Input.Fields[0].Kind)
	}
}

func TestPlanRequestInputChoices(t *testing.T) {
	pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "request_input", Input: json.RawMessage(`{"prompt":"Priya can only do Oct 20. Book it?","choices":[` +
			`{"label":" Offer a remote interview on Thursday ","detail":"Before your deadline","suggested":true},` +
			`{"label":"Book Oct 20 in person","detail":"3 days after your deadline"}]}`)},
	}}})
	got := pl.Next.Input
	if got == nil || len(got.Choices) != 2 {
		t.Fatalf("input request = %+v", got)
	}
	if got.Choices[0].Label != "Offer a remote interview on Thursday" || !got.Choices[0].Suggested || got.Choices[1].Suggested {
		t.Errorf("choices = %+v", got.Choices)
	}
}

func TestPlanRequestInputRefusesBadChoices(t *testing.T) {
	cases := []struct {
		name    string
		choices string
	}{
		{"one choice", `[{"label":"Go ahead"}]`},
		{"five choices", `[{"label":"a"},{"label":"b"},{"label":"c"},{"label":"d"},{"label":"e"}]`},
		{"two suggestions", `[{"label":"a","suggested":true},{"label":"b","suggested":true}]`},
		{"blank label", `[{"label":"a"},{"label":"  "}]`},
		{"same label twice", `[{"label":"Book it"},{"label":"book it"}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
				{Name: "request_input", Input: json.RawMessage(`{"prompt":"q","choices":` + tc.choices + `}`)},
			}}})
			if pl.Next.Kind == agent.DirectiveRequestInput {
				t.Errorf("next = %+v, want the bad choices refused", pl.Next)
			}
		})
	}
}

func TestPlanActionsAndFinishTogether(t *testing.T) {
	pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "email.send", Input: json.RawMessage(`{"to":"x"}`)},
		{Name: "finish", Input: json.RawMessage(`{"success":true}`)},
	}}})
	if len(pl.Actions) != 1 {
		t.Errorf("actions = %+v", pl.Actions)
	}
	if pl.Next.Kind != agent.DirectiveDone {
		t.Errorf("next = %v, want done", pl.Next.Kind)
	}
}

func TestPlanFirstControlToolWins(t *testing.T) {
	pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "sleep", Input: json.RawMessage(`{"seconds":10}`)},
		{Name: "finish", Input: json.RawMessage(`{"success":true}`)},
	}}})
	if pl.Next.Kind != agent.DirectiveSleep {
		t.Errorf("next = %v, want the first control tool (sleep) to win", pl.Next.Kind)
	}
}

func TestPlanUnsupportedModel(t *testing.T) {
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", &captureDriver{})
	p, _ := planner.New(reg, staticTools{model: "openai/gpt-4"}, planner.Config{})
	if _, err := p.Plan(context.Background(), shadway.Prompt{
		Messages: []shadway.Message{{Role: "user", Content: "x"}},
	}); err == nil {
		t.Error("Plan should fail for an unregistered model vendor")
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := planner.New(nil, staticTools{}, planner.Config{}); err == nil {
		t.Error("nil registry should fail")
	}
	if _, err := planner.New(modeldriver.NewRegistry(), nil, planner.Config{}); err == nil {
		t.Error("nil tool source should fail")
	}
}

// TestPlanKeepsMalformedCallsAsProposals proves the planner turns every tool
// call into a proposal and never lets one bad call kill the turn: a nameless
// call and an undecodable one become proposals the loop's preflight will reject,
// while the valid call in the same turn survives intact.
func TestPlanKeepsMalformedCallsAsProposals(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls: []modeldriver.ToolCall{
			{Name: "email.send", Input: json.RawMessage(`{"to":"a@b.com"}`)},
			{Name: "", Input: json.RawMessage(`{}`)},
			{Name: "email.send", Input: json.RawMessage(`not json`)},
		},
		Usage: &modeldriver.Usage{InputTokens: 10, OutputTokens: 10},
	}}
	pl := plan(t, d)
	if len(pl.Actions) != 3 {
		t.Fatalf("proposals = %d, want 3 (none dropped, none turn-killing)", len(pl.Actions))
	}
	if pl.Actions[0].Name != "email.send" || pl.Actions[0].ParseError != "" {
		t.Errorf("valid proposal = %+v", pl.Actions[0])
	}
	if pl.Actions[1].Name != "" || pl.Actions[1].ParseError != "" {
		t.Errorf("nameless proposal = %+v, want empty name and no parse error", pl.Actions[1])
	}
	if pl.Actions[2].ParseError == "" {
		t.Errorf("undecodable proposal = %+v, want a parse error", pl.Actions[2])
	}
}

func TestInvalidControlResponseRetainsUsage(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls: []modeldriver.ToolCall{
			{Name: "email.send", Input: json.RawMessage(`{"to":"a@b.com"}`)},
			{Name: "finish", Input: json.RawMessage(`{"success":`)},
		},
		Usage: &modeldriver.Usage{InputTokens: 900, OutputTokens: 42},
	}}
	pl := plan(t, d)
	if !pl.InvalidResponse || pl.Truncated || len(pl.Actions) != 0 || pl.Next.Kind != "" {
		t.Fatalf("invalid completion retained executable output: %+v", pl)
	}
	if pl.Inference == nil || !pl.Inference.InvalidResponse || pl.Inference.OutputTokens != 42 || pl.Inference.CompletedAt == nil {
		t.Fatalf("invalid completion lost accounting: %+v", pl.Inference)
	}
}

func TestPlanUpdatePlanRidesAlongsideTheDirective(t *testing.T) {
	pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "update_plan", Input: json.RawMessage(`{"add":[{"title":"Reach AP","done_when":"AP replies"}],"close":[{"id":"wi_0","status":"dropped","reason":"n/a"}],"commitments":[{"party":"Acme AP","direction":"received","description":"ACH","due":"2026-10-02","source_event":"e4"}],"notes":"AP first."}`)},
		{Name: "email.send", Input: json.RawMessage(`{"to":"ap@acme.example"}`)},
		{Name: "wait_for_event", Input: json.RawMessage(`{"timeout_seconds":86400}`)},
	}}})
	if pl.Update == nil || len(pl.Update.Add) != 1 || pl.Update.Add[0].Title != "Reach AP" || pl.Update.Notes != "AP first." {
		t.Fatalf("update = %+v", pl.Update)
	}
	if len(pl.Update.Commitments) != 1 || pl.Update.Commitments[0].Direction != agent.CommitmentReceived {
		t.Fatalf("commitments = %+v", pl.Update.Commitments)
	}
	if len(pl.Actions) != 1 || pl.Next.Kind != agent.DirectiveAwait {
		t.Fatalf("update_plan must not take the action or directive slot: actions %+v, next %+v", pl.Actions, pl.Next)
	}
}

func TestPlanKeepsAnUnparseableUpdatePlanAsANotice(t *testing.T) {
	pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "update_plan", Input: json.RawMessage(`{"add":"not a list"}`)},
		{Name: "finish", Input: json.RawMessage(`{"success":true}`)},
	}}})
	if pl.Update == nil || pl.Update.ParseError == "" {
		t.Fatalf("update = %+v, want a parse error the runtime reports next turn", pl.Update)
	}
	if pl.InvalidResponse || pl.Next.Kind != agent.DirectiveDone {
		t.Fatalf("a bad update_plan must not discard the rest of the turn: %+v", pl)
	}
}

func TestPlanInspectRequestsItemHistory(t *testing.T) {
	pl := plan(t, &captureDriver{out: modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: "inspect", Input: json.RawMessage(`{"item_id":"wi_2","event_refs":["e3"]}`)},
	}}})
	if pl.Inspect == nil || pl.Inspect.ItemID != "wi_2" || len(pl.Inspect.EventRefs) != 1 || !pl.Inspect.Valid() {
		t.Fatalf("inspect = %+v", pl.Inspect)
	}
}

func TestPlanOffersWorkingSetTools(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
	plan(t, d)
	names := map[string]bool{}
	for _, tool := range d.seen.Tools {
		names[tool.Name] = true
		if tool.Name == "update_plan" && !json.Valid(tool.InputSchema) {
			t.Fatal("update_plan schema is not valid JSON")
		}
	}
	if !names["update_plan"] || !names["inspect"] || names["note"] {
		t.Fatalf("tools = %v, want update_plan and inspect in place of note", names)
	}
}

func TestPlanRequestsConfiguredReasoningEffort(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", d)
	p, err := planner.New(reg, staticTools{model: "anthropic/claude-sonnet-4-5"}, planner.Config{ReasoningEffort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Plan(context.Background(), shadway.Prompt{Messages: []shadway.Message{{Role: "user", Content: "x"}}}); err != nil {
		t.Fatal(err)
	}
	if d.seen.ReasoningEffort != "low" {
		t.Fatalf("reasoning effort = %q, want the configured low", d.seen.ReasoningEffort)
	}
}

// toolsDriver is a captureDriver that declares tool support, which the
// planner requires of a routine model. refuse makes every call fail the way
// a workspace's model policy refuses one, before any vendor is called.
type toolsDriver struct {
	captureDriver
	calls  int
	refuse bool
}

func (d *toolsDriver) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	d.calls++
	if d.refuse {
		return modeldriver.Completion{}, modeldriver.NewPolicyError(modeldriver.CodeModelNotAllowed)
	}
	return d.captureDriver.Plan(ctx, req)
}

func (*toolsDriver) SupportsFeature(string, modeldriver.Feature) bool { return true }

// TestRoutineTurnUsesRoutineSettings proves a routine turn plans with the
// routine effort and model, and every other turn keeps the job's own.
func TestRoutineTurnUsesRoutineSettings(t *testing.T) {
	cases := []struct {
		name       string
		meta       map[string]string
		wantVendor string
		wantEffort string
	}{
		{name: "routine", meta: map[string]string{agent.MetaTurn: agent.TurnRoutine}, wantVendor: "openrouter", wantEffort: "low"},
		{name: "full turn", meta: nil, wantVendor: "anthropic", wantEffort: "medium"},
		{name: "routine retry", meta: map[string]string{agent.MetaTurn: agent.TurnRoutine, shadway.MetaPlanAttempt: "1"}, wantVendor: "anthropic", wantEffort: "low"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := &toolsDriver{captureDriver: captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}}
			fast := &toolsDriver{captureDriver: captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}}
			reg := modeldriver.NewRegistry()
			reg.Register("anthropic", task)
			reg.Register("openrouter", fast)
			p, err := planner.New(reg, staticTools{model: "anthropic/claude-sonnet-4-5"}, planner.Config{
				ReasoningEffort: "medium", RoutineReasoningEffort: "low",
				RoutineModel: "openrouter/anthropic/claude-haiku-5.5",
			})
			if err != nil {
				t.Fatal(err)
			}
			pl, err := p.Plan(context.Background(), shadway.Prompt{
				Messages: []shadway.Message{{Role: "user", Content: "x"}}, Meta: tc.meta,
			})
			if err != nil {
				t.Fatal(err)
			}
			used := task
			if tc.wantVendor == "openrouter" {
				used = fast
			}
			if used.calls != 1 || task.calls+fast.calls != 1 {
				t.Fatalf("calls: task %d, routine %d; want one call to %s", task.calls, fast.calls, tc.wantVendor)
			}
			if used.seen.ReasoningEffort != tc.wantEffort {
				t.Errorf("effort = %q, want %q", used.seen.ReasoningEffort, tc.wantEffort)
			}
			if got := pl.Inference.RequestedModel; !strings.HasPrefix(got, tc.wantVendor+"/") {
				t.Errorf("recorded model = %q, want the %s one", got, tc.wantVendor)
			}
		})
	}
}

// TestRoutineModelRefusedByPolicyFallsBack proves a workspace whose model
// policy refuses the routine model still plans, on the job's own model, in
// the same invocation.
func TestRoutineModelRefusedByPolicyFallsBack(t *testing.T) {
	task := &toolsDriver{captureDriver: captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}}
	refused := &toolsDriver{refuse: true}
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", task)
	reg.Register("openrouter", refused)
	p, err := planner.New(reg, staticTools{model: "anthropic/claude-sonnet-4-5"}, planner.Config{
		RoutineModel: "openrouter/anthropic/claude-haiku-5.5",
	})
	if err != nil {
		t.Fatal(err)
	}
	pl, err := p.Plan(context.Background(), shadway.Prompt{
		Messages: []shadway.Message{{Role: "user", Content: "x"}},
		Meta:     map[string]string{agent.MetaTurn: agent.TurnRoutine},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if refused.calls != 1 || task.calls != 1 {
		t.Fatalf("calls: routine %d, task %d; want the refusal then the job's model", refused.calls, task.calls)
	}
	if pl.Inference.RequestedModel != "anthropic/claude-sonnet-4-5" {
		t.Fatalf("recorded model = %q, want the job's model", pl.Inference.RequestedModel)
	}
}

// TestRetryReasonsLess proves a retry asks for low reasoning: the call before
// it ran out of room or answered badly, and hidden reasoning is what used the
// room up.
func TestRetryReasonsLess(t *testing.T) {
	for attempt, want := range map[string]string{"0": "", "1": "low", "2": "low"} {
		d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
		p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", nil)
		if _, err := p.Plan(context.Background(), shadway.Prompt{
			Messages: []shadway.Message{{Role: "user", Content: "x"}},
			Meta:     map[string]string{shadway.MetaPlanAttempt: attempt},
		}); err != nil {
			t.Fatal(err)
		}
		if d.seen.ReasoningEffort != want {
			t.Errorf("attempt %s asked for effort %q, want %q", attempt, d.seen.ReasoningEffort, want)
		}
	}
}

// slowDriver blocks until its call's context ends, like a model reasoning in
// circles.
type slowDriver struct{}

func (slowDriver) Plan(ctx context.Context, _ modeldriver.Request) (modeldriver.Completion, error) {
	<-ctx.Done()
	return modeldriver.Completion{}, ctx.Err()
}

// TestSlowCallFailsAsTransient proves a call past the planner's bound comes
// back as a transient inference error the loop retries, not as a crash.
func TestSlowCallFailsAsTransient(t *testing.T) {
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", slowDriver{})
	p, err := planner.New(reg, staticTools{model: "anthropic/claude-sonnet-4-5"}, planner.Config{CallTimeout: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Plan(context.Background(), shadway.Prompt{Messages: []shadway.Message{{Role: "user", Content: "x"}}})
	var ie *shadway.InferenceError
	if !errors.As(err, &ie) || !ie.Class.Retriable() {
		t.Fatalf("err = %v, want a retriable inference error", err)
	}
}

// openStepsPrompt is a prompt whose job has two open steps.
func openStepsPrompt() shadway.Prompt {
	return shadway.Prompt{
		Messages: []shadway.Message{{Role: "user", Content: "x"}},
		Meta:     map[string]string{agent.MetaOpenSteps: `[{"id":"wi_2","title":"Confirm he can hear clearly"},{"id":"wi_3","title":"Get a follow-up time"}]`},
	}
}

// TestFinishRequiresEveryOpenStep proves finish's schema names each open step
// as a required result, so finishing and closing the plan are one call.
func TestFinishRequiresEveryOpenStep(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn}}
	p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", nil)
	if _, err := p.Plan(context.Background(), openStepsPrompt()); err != nil {
		t.Fatal(err)
	}
	var finish *modeldriver.Tool
	for i := range d.seen.Tools {
		if d.seen.Tools[i].Name == "finish" {
			finish = &d.seen.Tools[i]
		}
	}
	if finish == nil {
		t.Fatal("no finish tool offered")
	}
	var schema struct {
		Required   []string `json:"required"`
		Properties struct {
			Steps struct {
				Required []string `json:"required"`
			} `json:"steps"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(finish.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(schema.Required, "steps") || !slices.Equal(schema.Properties.Steps.Required, []string{"wi_2", "wi_3"}) {
		t.Fatalf("finish schema = %s, want steps wi_2 and wi_3 required", finish.InputSchema)
	}
}

// TestFinishCarriesStepResults proves a finish's step results reach the loop,
// and one that leaves a step out is asked again rather than accepted.
func TestFinishCarriesStepResults(t *testing.T) {
	cases := []struct {
		name        string
		input       string
		wantInvalid bool
		wantSteps   int
	}{
		{
			name: "every step answered",
			input: `{"success":true,"summary":"He can hear clearly; 5 PM tomorrow.","steps":{` +
				`"wi_2":{"status":"done","result":"He said he can hear fine.","evidence":["a3"]},` +
				`"wi_3":{"status":"done","result":"5 PM tomorrow.","evidence":["a3"]}}}`,
			wantSteps: 2,
		},
		{
			name:        "a step left out",
			input:       `{"success":true,"steps":{"wi_2":{"status":"done","result":"ok","evidence":["a3"]}}}`,
			wantInvalid: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopEndTurn,
				ToolCalls: []modeldriver.ToolCall{{Name: "finish", Input: json.RawMessage(tc.input)}}}}
			p := newPlanner(t, d, "anthropic/claude-sonnet-4-5", nil)
			got, err := p.Plan(context.Background(), openStepsPrompt())
			if err != nil {
				t.Fatal(err)
			}
			if got.InvalidResponse != tc.wantInvalid || len(got.Next.Steps) != tc.wantSteps {
				t.Fatalf("invalid=%v steps=%+v, want invalid=%v and %d steps", got.InvalidResponse, got.Next.Steps, tc.wantInvalid, tc.wantSteps)
			}
		})
	}
}
