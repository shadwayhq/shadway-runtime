package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	_ "github.com/dbos-inc/dbos-transact-golang/dbos/driver/sqlite"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/scheduler"
)

// A fixed reference time; the mandate below expires an hour after it.
var ref = time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)

// --- Fakes (all guarded for the -race detector, since the workflow runs in its
// own goroutine while the test observes from another) -------------------------

type scriptedPlanner struct {
	mu            sync.Mutex
	plans         []agent.Plan
	whenExhausted agent.Plan
	calls         int
	prompts       []shadway.Prompt
	// errs, when set, scripts an error for the call at that index instead of
	// a plan, so a test can stand in for a failing model vendor.
	errs map[int]error
}

func (p *scriptedPlanner) Plan(_ context.Context, prompt shadway.Prompt) (agent.Plan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prompts = append(p.prompts, prompt)
	i := p.calls
	p.calls++
	if err, ok := p.errs[i]; ok {
		return agent.Plan{}, err
	}
	if i < len(p.plans) {
		return p.plans[i], nil
	}
	return p.whenExhausted, nil
}

func (p *scriptedPlanner) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// seenPrompts returns every prompt the planner was handed, in wake order, so tests
// can assert what the loop surfaced to it (e.g. Meta["input_provided"]).
func (p *scriptedPlanner) seenPrompts() []shadway.Prompt {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.prompts)
}

type memStore struct {
	mu    sync.Mutex
	task  agent.Task
	state agent.State
}

func (s *memStore) LoadTask(context.Context, string) (agent.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.task, nil
}

func (s *memStore) LoadState(context.Context, string) (agent.State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, nil
}

func (s *memStore) SaveState(_ context.Context, _ string, st agent.State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = st
	return nil
}

func (s *memStore) snapshot() agent.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// stampingCompiler is a fake ProposalCompiler that compiles a proposal into an
// action and applies fixed param labels — standing in for the runtime compiler's
// labeling so a test can exercise behavior that reads a param's confidentiality.
type stampingCompiler struct {
	labels map[string]shadway.SecurityLabel
}

func (c stampingCompiler) Compile(_ context.Context, _ agent.Task, _ agent.State, p shadway.ProposedAction) (shadway.Action, error) {
	return shadway.Action{
		Name:              p.Name,
		Params:            p.Params,
		Basis:             p.Basis,
		IssueID:           p.IssueID,
		Cites:             p.Cites,
		InferenceSecurity: p.InferenceSecurity,
		ParamLabels:       c.labels,
	}, nil
}

type recordingExecutor struct {
	mu          sync.Mutex
	reqs        []channel.ExecuteRequest
	result      shadway.Result
	observation *shadway.Observation // returned with every outcome when set
	// deferUntil scripts platform-admission deferrals: each call consumes the front
	// entry, and a non-zero one returns a DeferUntil outcome (the effect did not run)
	// instead of the result. Once exhausted, calls run normally. It models the
	// effect-layer AdmitEffect returning Defer before it charges anything.
	deferUntil []time.Time
}

func (e *recordingExecutor) Execute(_ context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reqs = append(e.reqs, req)
	if len(e.deferUntil) > 0 {
		at := e.deferUntil[0]
		e.deferUntil = e.deferUntil[1:]
		if !at.IsZero() {
			return channel.ExecuteOutcome{DeferUntil: at}, nil
		}
	}
	return channel.ExecuteOutcome{Result: e.result, Observation: e.observation}, nil
}

func (e *recordingExecutor) calls() []channel.ExecuteRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.reqs)
}

type recordingRecorder struct {
	mu     sync.Mutex
	events []agent.Event
	seen   map[struct{ taskID, eventID string }]struct{}
}

func (r *recordingRecorder) Record(_ context.Context, taskID string, e agent.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e.ID == "" {
		return errors.New("recordingRecorder: event ID is required")
	}
	if r.seen == nil {
		r.seen = make(map[struct{ taskID, eventID string }]struct{})
	}
	key := struct{ taskID, eventID string }{taskID, e.ID}
	if _, duplicate := r.seen[key]; duplicate {
		return nil
	}
	r.seen[key] = struct{}{}
	r.events = append(r.events, e)
	return nil
}

func (r *recordingRecorder) all() []agent.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

type recordingNotifier struct {
	mu   sync.Mutex
	sent []shadway.Notification
	seen map[string]struct{}
}

func (n *recordingNotifier) Notify(_ context.Context, note shadway.Notification) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if note.IdempotencyKey == "" {
		return errors.New("recordingNotifier: idempotency key is required")
	}
	if n.seen == nil {
		n.seen = make(map[string]struct{})
	}
	if _, duplicate := n.seen[note.IdempotencyKey]; duplicate {
		return nil
	}
	n.seen[note.IdempotencyKey] = struct{}{}
	n.sent = append(n.sent, note)
	return nil
}

func (n *recordingNotifier) waitForOne(timeout time.Duration) (shadway.Notification, bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		n.mu.Lock()
		if len(n.sent) > 0 {
			note := n.sent[0]
			n.mu.Unlock()
			return note, true
		}
		n.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	return shadway.Notification{}, false
}

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

type sequenceClock struct {
	mu    sync.Mutex
	times []time.Time
	next  int
}

func (c *sequenceClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.times) == 0 {
		return time.Time{}
	}
	if c.next >= len(c.times) {
		return c.times[len(c.times)-1]
	}
	now := c.times[c.next]
	c.next++
	return now
}

// --- Harness -----------------------------------------------------------------

type harness struct {
	rt       *scheduler.Runtime
	planner  *scriptedPlanner
	store    *memStore
	executor *recordingExecutor
	recorder *recordingRecorder
	notifier *recordingNotifier
	agent    *agent.Agent
}

func newHarness(t *testing.T, task agent.Task, plans []agent.Plan, clock shadway.Clock, cfg agent.Config) *harness {
	return newHarnessWith(t, task, plans, clock, cfg, nil)
}

// newHarnessWith is newHarness plus a hook to set the optional deps (Compiler,
// ContextRecorder) before construction.
func newHarnessWith(t *testing.T, task agent.Task, plans []agent.Plan, clock shadway.Clock, cfg agent.Config, mutate func(*agent.Deps)) *harness {
	t.Helper()
	h := &harness{
		planner:  &scriptedPlanner{plans: plans, whenExhausted: agent.Plan{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "script exhausted"}}},
		store:    &memStore{task: task},
		executor: &recordingExecutor{result: shadway.Result{OK: true}},
		recorder: &recordingRecorder{},
		notifier: &recordingNotifier{},
	}

	deps := agent.Deps{
		Planner:  h.planner,
		Store:    h.store,
		Executor: h.executor,
		Recorder: h.recorder,
		Notifier: h.notifier,
		Clock:    clock,
	}
	if mutate != nil {
		mutate(&deps)
	}
	ag, err := agent.New(deps, cfg)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	h.agent = ag

	rt, err := scheduler.New(context.Background(), scheduler.Config{
		AppName:           "agent-test",
		AppVersion:        "test",
		SystemDatabaseURL: "sqlite:" + filepath.Join(t.TempDir(), "dbos.sqlite"),
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	dbos.RegisterWorkflow(rt.DBOS(), ag.Run)
	if err := rt.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop() })
	h.rt = rt
	return h
}

func (h *harness) start(t *testing.T, taskID string) dbos.WorkflowHandle[agent.Outcome] {
	t.Helper()
	handle, err := dbos.RunWorkflow(h.rt.DBOS(), h.agent.Run, taskID, dbos.WithWorkflowID(taskID))
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}
	return handle
}

// cancelTask is scoped to the "browser" capability, allows "browser.cancel" and
// "browser.accept_offer", caps spend at 500 minor units, and pauses (rather than
// hard-denies) at the spend boundary.
func cancelTask() agent.Task {
	return agent.Task{
		ID:     "task-1",
		Family: "cancel_subscription",
		Goal:   "cancel the user's Hulu subscription",
		Grants: []shadway.Grant{{Capability: "browser", CredentialRef: "cred-1"}},
		Mandate: shadway.Mandate{
			Version:      1,
			ExpiresAt:    ref.Add(time.Hour),
			Capabilities: []string{"browser"},
			Allow: []shadway.Rule{
				{ID: "a-cancel", Action: "browser.cancel"},
				{ID: "a-offer", Action: "browser.accept_offer"},
			},
			Limits:     shadway.Limits{MaxSpendMinor: 500, MaxActions: 10},
			OnBoundary: shadway.BoundaryPause,
		},
	}
}

// --- Tests -------------------------------------------------------------------

func TestNewRequiresAllDeps(t *testing.T) {
	t.Parallel()
	_, err := agent.New(agent.Deps{}, agent.Config{})
	if err == nil {
		t.Fatal("expected an error for missing dependencies")
	}
}

func TestHappyPath(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "cancelled"},
	}}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	// The summary is runtime-authored, never the model's terminal prose: the
	// planner said "cancelled" but the person sees the runtime's account.
	if out.Status != agent.StatusDone || out.Summary != "Completed." {
		t.Fatalf("outcome = %+v, want done with a runtime-authored summary", out)
	}

	calls := h.executor.calls()
	if len(calls) != 1 {
		t.Fatalf("executor calls = %d, want 1", len(calls))
	}
	req := calls[0]
	if req.Action.Name != "browser.cancel" || req.Capability != "browser" || req.CredentialRef != "cred-1" {
		t.Errorf("execute request = %+v, want browser.cancel routed to the browser grant with cred-1", req)
	}
	if req.Decision.Verdict != shadway.Allow {
		t.Errorf("executed with verdict %s, want allow", req.Decision.Verdict)
	}
	// The loop must hand the executor a deterministic idempotency key derived from
	// the task's coordinates (workflow "task-1", wake 0, action 0), so a replay
	// recomputes the identical key and the channel can dedupe the external effect.
	if req.IdempotencyKey != "exec:task-1:0:0" {
		t.Errorf("idempotency key = %q, want exec:task-1:0:0", req.IdempotencyKey)
	}
	if evs := h.recorder.all(); len(evs) != 1 || evs[0].Decision.Verdict != shadway.Allow || evs[0].Result == nil || !evs[0].Result.OK {
		t.Errorf("recorded events = %+v, want one allowed+ok event", evs)
	} else if evs[0].ID != "event:6:task-1:0:0:execution" {
		t.Errorf("event ID = %q, want deterministic execution identity", evs[0].ID)
	}
	if h.store.snapshot().Status != agent.StatusDone {
		t.Errorf("persisted status = %s, want done", h.store.snapshot().Status)
	}
}

// TestDirectiveFailIsTerminalNonSuccess proves the honest-outcome primitive: a
// planner that finishes WITHOUT achieving its goal returns DirectiveFail, which lands
// in StatusFailed — never StatusDone — so a consumer can treat StatusDone as the sole
// success signal and never mistake a completed-but-unmet run for a win.
func TestDirectiveFailIsTerminalNonSuccess(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveFail, Summary: "could not sign in"},
	}}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusFailed {
		t.Fatalf("outcome status = %s, want failed (Fail must not read as Done)", out.Status)
	}
	// The projected summary is runtime-authored: the model declared the failure
	// ("could not sign in"), but the person sees the runtime's account, not the
	// model's prose.
	if out.Summary != "Could not complete the task." {
		t.Fatalf("summary = %q, want a runtime-authored failure summary", out.Summary)
	}
	if h.store.snapshot().Status != agent.StatusFailed {
		t.Errorf("persisted status = %s, want failed", h.store.snapshot().Status)
	}
}

// TestRequestInputCarriesChoices proves a question between options reaches the
// application with its choices, and still answers through one text field.
func TestRequestInputCarriesChoices(t *testing.T) {
	t.Parallel()
	choices := []agent.InputChoice{
		{Label: "Offer a remote interview on Thursday", Detail: "Before your deadline", Suggested: true},
		{Label: "Book Oct 20 in person", Detail: "3 days after your deadline"},
	}
	plans := []agent.Plan{
		{Next: agent.Directive{
			Kind:  agent.DirectiveRequestInput,
			Input: &agent.InputRequest{Prompt: "Priya can only do Oct 20. Book it?", Choices: choices},
		}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "booked"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, nil)
	handle := h.start(t, "task-1")

	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no input-request notification was sent")
	}
	var got []agent.InputChoice
	if err := json.Unmarshal([]byte(note.Meta["input_choices"]), &got); err != nil || len(got) != 2 || !got[0].Suggested {
		t.Fatalf("input_choices = %q (%v)", note.Meta["input_choices"], err)
	}
	var action struct {
		Arguments struct {
			Choices []agent.InputChoice `json:"choices"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(note.Meta["action"]), &action); err != nil || len(action.Arguments.Choices) != 2 {
		t.Fatalf("action = %q (%v), want the choices in its arguments", note.Meta["action"], err)
	}
	if note.Meta["field_name"] != "response" {
		t.Errorf("field_name = %q, want the one text field a choice answers", note.Meta["field_name"])
	}
	if err := scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{Approved: true}); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if out, err := handle.GetResult(); err != nil || out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v (%v), want done", out, err)
	}
}

// TestRequestInputNotifiesAndResumesOnSignal proves the user-input primitive end to
// end: the loop notifies with the request's prompt and routing, parks durably, and —
// the moment the application wakes the topic — re-plans with Meta["input_provided"]
// set on exactly that one wake. The signal is a bare ping: the user's actual answer
// never rides it (DBOS persists signals), which is the secret-hygiene contract.
func TestRequestInputNotifiesAndResumesOnSignal(t *testing.T) {
	t.Parallel()
	cleaner := new(recordingInputCleaner)
	plans := []agent.Plan{
		{Next: agent.Directive{
			Kind: agent.DirectiveRequestInput,
			Input: &agent.InputRequest{
				Prompt: "Enter the code Hulu emailed you.",
				Fields: []agent.InputField{{Name: "otp", Label: "Code", Kind: agent.InputCode}},
			},
		}},
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "cancelled"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(deps *agent.Deps) {
		deps.EphemeralInputCleaner = cleaner
	})
	handle := h.start(t, "task-1")

	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no input-request notification was sent")
	}
	if note.Body != "Enter the code Hulu emailed you." {
		t.Errorf("notification body = %q, want the request prompt", note.Body)
	}
	if note.IdempotencyKey == "" {
		t.Error("notification carried no idempotency key")
	}
	if note.Meta["kind"] != "input_request" || note.Meta["workflow_id"] != "task-1" {
		t.Errorf("notification meta = %+v, want kind=input_request routed to task-1", note.Meta)
	}
	if note.Meta["field_name"] != "otp" || note.Meta["field_kind"] != "code" {
		t.Errorf("field meta = %+v, want otp/code", note.Meta)
	}
	for _, key := range []string{"action", "action_digest", "requested_at", "expires_at", "input_fields"} {
		if note.Meta[key] == "" {
			t.Errorf("notification omitted %s", key)
		}
	}
	topic := note.Meta["resume_topic"]
	if topic == "" {
		t.Fatal("notification carried no resume_topic")
	}

	// The application routed the secret out-of-band; the signal is only a ping.
	if err := scheduler.Wake(h.rt, "task-1", topic, agent.Signal{Approved: true, Note: "input provided", InputRef: "apr_input"}); err != nil {
		t.Fatalf("Wake: %v", err)
	}

	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done after the input arrived", out)
	}

	prompts := h.planner.seenPrompts()
	if len(prompts) != 2 {
		t.Fatalf("planner saw %d prompts, want 2", len(prompts))
	}
	if prompts[0].Meta["input_provided"] != "" {
		t.Error("first wake must not claim input was provided")
	}
	if prompts[1].Meta["input_provided"] != "true" {
		t.Error("the wake after a satisfied request must surface input_provided=true")
	}
	calls := h.executor.calls()
	if len(calls) != 1 || calls[0].EphemeralInputRef != "apr_input" {
		t.Fatalf("executor calls = %+v, want the one-shot input on the retried action", calls)
	}
	if got := cleaner.calls(); !slices.Equal(got, []string{"apr_input"}) {
		t.Fatalf("cleanup calls = %v, want [apr_input]", got)
	}
}

// TestRequestInputTimesOutAsPaused: a request nobody answers is not a failure — the
// run parks as StatusPaused, resumable later.
func TestRequestInputTimesOutAsPaused(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{Next: agent.Directive{
		Kind:  agent.DirectiveRequestInput,
		Input: &agent.InputRequest{Prompt: "code?", Timeout: 200 * time.Millisecond},
	}}}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused (resumable), not failed", out)
	}
}

func TestDeniedActionIsNotExecuted(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.delete_account"}}, // not in the mandate's allow set
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}
	if calls := h.executor.calls(); len(calls) != 0 {
		t.Errorf("executor was called %d times for a denied action; want 0", len(calls))
	}
	evs := h.recorder.all()
	if len(evs) != 1 || evs[0].Decision.Verdict != shadway.Deny {
		t.Fatalf("recorded events = %+v, want one denied event", evs)
	}
	if evs[0].Decision.Reason != "no_matching_allow" {
		t.Errorf("deny reason = %q, want no_matching_allow", evs[0].Decision.Reason)
	}
}

// TestNoGrantIsRecordedNotFatal pins the mandate/grants drift contract: an
// action the gateway ALLOWS (its capability is in the mandate) but whose
// capability the task holds no grant for must surface as a failed result with
// the stable no_grant code — recorded, visible to the planner, and fatal to
// nothing — rather than reaching the executor or killing the run.
func TestNoGrantIsRecordedNotFatal(t *testing.T) {
	t.Parallel()
	task := cancelTask()
	// The mandate grants the email world and allows the send, but issuance forgot
	// the email grant — the drift under test.
	task.Mandate.Capabilities = append(task.Mandate.Capabilities, "email")
	task.Mandate.Allow = append(task.Mandate.Allow, shadway.Rule{ID: "a-send", Action: "email.send"})
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "email.send"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarness(t, task, plans, fixedClock{ref}, agent.Config{})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done (a missing grant must not kill the run)", out)
	}
	if calls := h.executor.calls(); len(calls) != 0 {
		t.Errorf("executor was called %d times without a grant; want 0", len(calls))
	}
	evs := h.recorder.all()
	if len(evs) != 1 || evs[0].Result == nil {
		t.Fatalf("recorded events = %+v, want one event carrying a result", evs)
	}
	if evs[0].Result.OK || evs[0].Result.Err != agent.ErrCodeNoGrant {
		t.Errorf("result = %+v, want failed with err %q", evs[0].Result, agent.ErrCodeNoGrant)
	}
}

func TestExpiredMandateStopsBeforePlanning(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveDone}}}
	// Clock is past the mandate's expiry.
	h := newHarness(t, cancelTask(), plans, fixedClock{ref.Add(2 * time.Hour)}, agent.Config{})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusExpired {
		t.Fatalf("outcome = %+v, want expired", out)
	}
	if h.planner.callCount() != 0 {
		t.Errorf("planner was called %d times on an expired mandate; want 0", h.planner.callCount())
	}
}

// scriptedController drives the Controller port from a preset list: the Nth
// Check returns the Nth entry, and once the script is exhausted it returns a
// zero Control (no command), so a task runs freely after any scripted commands.
type scriptedController struct {
	mu     sync.Mutex
	script []agent.Control
	calls  int
}

func (c *scriptedController) Check(context.Context, string) (agent.Control, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := c.calls
	c.calls++
	if i < len(c.script) {
		return c.script[i], nil
	}
	return agent.Control{}, nil
}

func (c *scriptedController) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// TestControllerCancelStopsAtWakeTop proves an out-of-band cancel ends the run
// terminally before any planning or action happens on that wake.
func TestControllerCancelStopsAtWakeTop(t *testing.T) {
	t.Parallel()
	ctrl := &scriptedController{script: []agent.Control{{Canceled: true}}}
	plans := []agent.Plan{{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveDone}}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Controller = ctrl
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusCanceled {
		t.Fatalf("outcome = %+v, want canceled", out)
	}
	if h.planner.callCount() != 0 {
		t.Errorf("planner called %d times after a cancel; want 0", h.planner.callCount())
	}
	if calls := h.executor.calls(); len(calls) != 0 {
		t.Errorf("executor ran %d actions after a cancel; want 0", len(calls))
	}
	if h.store.snapshot().Status != agent.StatusCanceled {
		t.Errorf("persisted status = %s, want canceled", h.store.snapshot().Status)
	}
}

// TestControllerPauseStopsAtWakeTop proves an out-of-band pause ends the run as
// resumable-paused, again before any planning happens on that wake.
func TestControllerPauseStopsAtWakeTop(t *testing.T) {
	t.Parallel()
	ctrl := &scriptedController{script: []agent.Control{{PauseRequested: true}}}
	plans := []agent.Plan{{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveDone}}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Controller = ctrl
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused", out)
	}
	if h.planner.callCount() != 0 {
		t.Errorf("planner called %d times after a pause; want 0", h.planner.callCount())
	}
}

// TestControllerPauseTakesEffectAtNextBoundary proves the command is honored at a
// DURABLE boundary, not mid-action: a task allowed to run one wake completes that
// wake's action and directive, then pauses at the top of the next wake.
func TestControllerPauseTakesEffectAtNextBoundary(t *testing.T) {
	t.Parallel()
	// Clear on the first wake, pause on the second.
	ctrl := &scriptedController{script: []agent.Control{{}, {PauseRequested: true}}}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveContinue},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Controller = ctrl
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused", out)
	}
	if h.planner.callCount() != 1 {
		t.Errorf("planner calls = %d, want exactly one wake of work before the pause", h.planner.callCount())
	}
	if calls := h.executor.calls(); len(calls) != 1 {
		t.Errorf("executor calls = %d, want the first wake's single action to have run", len(calls))
	}
}

// TestControllerIdleLetsTaskRun proves the port is inert when it commands
// nothing: a wired Controller that always returns a zero Control leaves the
// outcome identical to having no Controller at all.
func TestControllerIdleLetsTaskRun(t *testing.T) {
	t.Parallel()
	ctrl := &scriptedController{} // empty script: every Check returns a zero Control
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "cancelled"},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Controller = ctrl
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	// The summary is runtime-authored, never the model's terminal prose: the
	// planner said "cancelled" but the person sees the runtime's account.
	if out.Status != agent.StatusDone || out.Summary != "Completed." {
		t.Fatalf("outcome = %+v, want done with a runtime-authored summary", out)
	}
	if ctrl.callCount() == 0 {
		t.Error("Controller was never consulted; the wake-top check did not run")
	}
}

// scriptedTaskStore returns a different task on successive LoadTask calls,
// modeling a mandate amended between wakes; once the script is exhausted it
// holds on the last task. LoadState/SaveState come from the embedded memStore.
type scriptedTaskStore struct {
	*memStore
	mu    sync.Mutex
	tasks []agent.Task
	loads int
}

func (s *scriptedTaskStore) LoadTask(context.Context, string) (agent.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.loads
	s.loads++
	if i >= len(s.tasks) {
		i = len(s.tasks) - 1
	}
	return s.tasks[i], nil
}

func (s *scriptedTaskStore) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

// TestTaskReloadedEachWakeBindsExpiry proves the per-wake reload takes effect: a
// task whose mandate is live on the first wake but reloads to an expired mandate
// on the second ends the run as expired — the loop acted on the amended
// authority, not the one it started with.
func TestTaskReloadedEachWakeBindsExpiry(t *testing.T) {
	t.Parallel()
	live := cancelTask() // ExpiresAt = ref + 1h
	expired := cancelTask()
	expired.Mandate.ExpiresAt = ref.Add(-time.Hour) // amended to already-expired
	store := &scriptedTaskStore{memStore: &memStore{}, tasks: []agent.Task{live, live, live, live, expired}}

	// Wake 0 does one action and continues; on wake 1 the reloaded expired mandate
	// stops the run before planning.
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveContinue},
	}}
	h := newHarnessWith(t, live, plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Store = store
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusExpired {
		t.Fatalf("outcome = %+v, want expired from the reloaded mandate", out)
	}
	if h.planner.callCount() != 1 {
		t.Errorf("planner calls = %d, want one wake of work before the reloaded expiry", h.planner.callCount())
	}
	if store.loadCount() != 5 {
		t.Errorf("LoadTask calls = %d, want wake, action boundary, execution, continuation, then expired wake", store.loadCount())
	}
}

// TestTaskReloadBindsTightenedAuthority proves an amendment that REMOVES a
// permission binds mid-run: an action allowed on the first wake is denied on the
// second once the reloaded mandate no longer allows it.
func TestTaskReloadBindsTightenedAuthority(t *testing.T) {
	t.Parallel()
	allowed := cancelTask()
	tightened := cancelTask()
	tightened.Mandate.Allow = nil // the amendment revokes every allow rule
	store := &scriptedTaskStore{memStore: &memStore{}, tasks: []agent.Task{allowed, allowed, allowed, tightened}}

	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveDone}},
	}
	h := newHarnessWith(t, allowed, plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Store = store
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}
	// Only wake 0's action executed; wake 1's identical proposal was denied by the
	// reloaded, tightened mandate.
	if calls := h.executor.calls(); len(calls) != 1 {
		t.Fatalf("executor calls = %d, want only the first wake's action to have run", len(calls))
	}
	var deniedOnWake1 bool
	for _, ev := range h.recorder.all() {
		if ev.Wake == 1 && ev.Decision.Verdict == shadway.Deny {
			deniedOnWake1 = true
		}
	}
	if !deniedOnWake1 {
		t.Error("wake 1's action was not denied; the tightened authority did not bind")
	}
}

// recordingWakeObserver captures the lifecycle events the loop reports, in order.
type recordingWakeObserver struct {
	mu     sync.Mutex
	events []agent.WakeEvent
}

type recordingApprovalObserver struct {
	mu  sync.Mutex
	key string
	at  time.Time
}

type recordingInputCleaner struct {
	mu   sync.Mutex
	refs []string
}

func (c *recordingInputCleaner) DeleteEphemeral(_ context.Context, ref string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refs = append(c.refs, ref)
	return nil
}

func (c *recordingInputCleaner) calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.refs)
}

func (o *recordingApprovalObserver) ExpireApproval(
	_ context.Context,
	key string,
	at time.Time,
) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.key = key
	o.at = at
	return nil
}

func (o *recordingApprovalObserver) result() (string, time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.key, o.at
}

func (o *recordingWakeObserver) Observe(_ context.Context, _ string, ev agent.WakeEvent) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, ev)
	return nil
}

// all returns every observed wake event in order.
func (o *recordingWakeObserver) all() []agent.WakeEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]agent.WakeEvent(nil), o.events...)
}

// trace renders the observed lifecycle as a single readable string, e.g.
// "started > parked:sleep > started > finished:done", so a test can assert the
// whole sequence at once.
func (o *recordingWakeObserver) trace() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	parts := make([]string, len(o.events))
	for i, e := range o.events {
		switch e.Kind {
		case agent.WakeParked:
			parts[i] = "parked:" + string(e.Park)
		case agent.WakeFinished:
			parts[i] = "finished:" + string(e.Status)
		default:
			parts[i] = string(e.Kind)
		}
	}
	return strings.Join(parts, " > ")
}

// TestWakeObserverReportsStartAndFinish proves the simplest lifecycle: a one-wake
// task reports started, then finished with its terminal status.
func TestWakeObserverReportsStartAndFinish(t *testing.T) {
	t.Parallel()
	obs := &recordingWakeObserver{}
	// No action this wake, so the only lifecycle events are the start and the
	// finish — progress is reported per executed action, tested separately.
	plans := []agent.Plan{{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.WakeObserver = obs
	})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := obs.trace(); got != "started > finished:done" {
		t.Fatalf("lifecycle = %q, want started > finished:done", got)
	}
}

// TestTruncatedPlanRetriesAsSeparateAttempts proves the planning contract: a
// truncated completion is never acted on, each retry is its own model call
// with an advancing attempt stamp, and every call — the discarded ones
// included — is recorded as its own inference event.
func TestTruncatedPlanRetriesAsSeparateAttempts(t *testing.T) {
	t.Parallel()
	truncated := agent.Plan{
		Truncated: true,
		// A truncated plan must carry nothing to act on; if the loop ever acted on
		// it this action would execute, which the executor count below catches.
		Inference: &shadway.InferenceUsage{Purpose: shadway.InferencePlanner, OutputTokens: 4096, Truncated: true},
	}
	final := agent.Plan{
		Actions:   []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:      agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
		Inference: &shadway.InferenceUsage{Purpose: shadway.InferencePlanner, OutputTokens: 900},
	}
	h := newHarness(t, cancelTask(), []agent.Plan{truncated, truncated, final}, fixedClock{ref}, agent.Config{})
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %s, want done", out.Status)
	}
	if got := h.planner.callCount(); got != 3 {
		t.Errorf("planner calls = %d, want 3 (two truncated attempts, then a plan)", got)
	}
	wantStamps := []string{"0", "1", "2"}
	for i, p := range h.planner.seenPrompts() {
		if got := p.Meta[shadway.MetaPlanAttempt]; got != wantStamps[i] {
			t.Errorf("call %d carried attempt stamp %q, want %q", i, got, wantStamps[i])
		}
	}
	if got := len(h.executor.calls()); got != 1 {
		t.Errorf("executed actions = %d, want 1: a truncated plan must never execute", got)
	}
	var inferences []agent.Event
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventInferenceCompleted {
			inferences = append(inferences, ev)
		}
	}
	if len(inferences) != 3 {
		t.Fatalf("inference events = %d, want one per model call", len(inferences))
	}
	for i, ev := range inferences {
		if ev.Inference == nil || ev.Inference.Attempt != i {
			t.Errorf("inference event %d attempt = %+v, want %d", i, ev.Inference, i)
		}
		if ev.Wake != 0 {
			t.Errorf("inference event %d wake = %d, want 0", i, ev.Wake)
		}
	}
	if !inferences[0].Inference.Truncated || inferences[2].Inference.Truncated {
		t.Error("truncation must be recorded on the discarded attempts and not on the kept one")
	}
}

// TestInferenceProseIsRecordedButNeverReplayed pins the retention contract:
// what the model said reaches the ledger verbatim, is stripped from the replay
// state, and never appears in a later prompt's transcript.
func TestInferenceProseIsRecordedButNeverReplayed(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{Next: agent.Directive{Kind: agent.DirectiveContinue}, Inference: &shadway.InferenceUsage{
			Purpose: shadway.InferencePlanner, Text: "I will send the email now.", Reasoning: "The user asked for an email; email.send fits.",
		}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	var recorded *agent.Event
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventInferenceCompleted {
			ev := ev
			recorded = &ev
		}
	}
	if recorded == nil || recorded.Inference.Text != "I will send the email now." || recorded.Inference.Reasoning == "" {
		t.Fatalf("the ledger must keep the model's prose verbatim, got %+v", recorded)
	}
	for _, ev := range h.store.snapshot().History {
		if ev.Inference != nil && (ev.Inference.Text != "" || ev.Inference.Reasoning != "") {
			t.Errorf("replay state must not carry prose: %+v", ev.Inference)
		}
	}
	prompts := h.planner.seenPrompts()
	if len(prompts) < 2 {
		t.Fatalf("want two wakes, got %d prompts", len(prompts))
	}
	for _, m := range prompts[1].Messages {
		if m.Content == "" {
			t.Error("an inference event must not render as a blank transcript line")
		}
		if strings.Contains(m.Content, "send the email now") {
			t.Error("the model's own prose must never be fed back into its prompt")
		}
	}
}

// TestExhaustedPlanRetriesBackOffThenPause proves exhaustion is not a mandate
// failure: the wake sleeps and re-plans, and only a sustained run of failed
// wakes parks the run as resumable StatusPaused.
func TestExhaustedPlanRetriesBackOffThenPause(t *testing.T) {
	t.Parallel()
	obs := &recordingWakeObserver{}
	truncated := agent.Plan{Truncated: true, Inference: &shadway.InferenceUsage{Purpose: shadway.InferencePlanner}}
	// PlanRetries -1 disables retrying so each truncated wake is one call;
	// MaxPlanFailures 2 pauses on the second consecutive failed wake.
	h := newHarnessWith(t, cancelTask(), []agent.Plan{truncated, truncated, truncated}, fixedClock{ref},
		agent.Config{PlanRetries: -1, PlanBackoff: time.Millisecond, MaxPlanFailures: 2},
		func(d *agent.Deps) { d.WakeObserver = obs })
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("status = %s, want paused (resumable), not a terminal failure", out.Status)
	}
	if got := obs.trace(); got != "started > parked:sleep > started > finished:paused" {
		t.Fatalf("lifecycle = %q, want a backoff sleep before the pause", got)
	}
	if got := len(h.executor.calls()); got != 0 {
		t.Errorf("executed actions = %d, want 0", got)
	}
}

// TestBillingFailurePausesRunResumably proves the policy for a failure only a
// person can fix: no retry, no dead workflow — the run pauses with the reason
// in its summary, and nothing executed.
func TestBillingFailurePausesRunResumably(t *testing.T) {
	t.Parallel()
	billing := shadway.NewInferenceError(shadway.InferenceBilling, "openrouter", 402, "Insufficient credits", 0, nil)
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, agent.Config{})
	h.planner.errs = map[int]error{0: billing}
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v, want a paused outcome not a workflow error", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("status = %s, want paused", out.Status)
	}
	// The summary is runtime-authored: a person can act on it, and it never leaks
	// the vendor's raw text, which rides the inference.failed ledger entry instead.
	if !strings.Contains(out.Summary, "billing attention") {
		t.Errorf("summary = %q, want a runtime-authored billing reason", out.Summary)
	}
	if strings.Contains(out.Summary, "Insufficient credits") {
		t.Errorf("summary = %q, must not leak the vendor's raw message", out.Summary)
	}
	if got := h.planner.callCount(); got != 1 {
		t.Errorf("planner calls = %d, want 1: a billing failure must not be retried", got)
	}
	// The failed call is recorded as inference.failed, and the vendor's message is
	// there for an operator.
	var failure *agent.Event
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventInferenceFailed {
			ev := ev
			failure = &ev
		}
	}
	if failure == nil || failure.InferenceFailure == nil ||
		failure.InferenceFailure.Class != "billing" ||
		!strings.Contains(failure.InferenceFailure.Message, "Insufficient credits") {
		t.Errorf("inference.failed entry = %+v, want the class and vendor message", failure)
	}
	if got := len(h.executor.calls()); got != 0 {
		t.Errorf("executed actions = %d, want 0", got)
	}
}

// TestTransientFailureIsRetriedWithinWake proves a reset connection is retried
// within the same wake — each retry its own durable call and its own recorded
// inference.failed — and the wake then proceeds as if it never happened.
func TestTransientFailureIsRetriedWithinWake(t *testing.T) {
	t.Parallel()
	reset := shadway.NewInferenceError(shadway.InferenceTransient, "openrouter", 0, "connection reset by peer", 0, nil)
	plans := []agent.Plan{{}, {}, {Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}}}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{InferenceRetryBackoff: time.Millisecond})
	h.planner.errs = map[int]error{0: reset, 1: reset}
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %s, want done after transient retries", out.Status)
	}
	if got := h.planner.callCount(); got != 3 {
		t.Errorf("planner calls = %d, want 3 (two resets, then a plan)", got)
	}
	// Each failed physical call is its own ledger entry: one durable call, one
	// recorded inference, no hidden in-step retries.
	var failed int
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventInferenceFailed {
			failed++
		}
	}
	if failed != 2 {
		t.Errorf("inference.failed events = %d, want 2 (one per reset)", failed)
	}
	if st := h.store.snapshot(); st.PlanFailures != 0 {
		t.Errorf("plan failures = %d, want 0: in-wake retries are not failed wakes", st.PlanFailures)
	}
}

// TestMalformedResponseStormIsBounded is the direct regression for the F3 storm:
// a model that keeps emitting malformed completions (the live Qwen empty-tool-name
// bug) can no longer make ~60 calls in one wake. The wake spends exactly its
// budget of physical calls, every one recorded as inference.failed (none hidden in
// a retrying step), then the run pauses for attention instead of hammering the
// vendor.
func TestMalformedResponseStormIsBounded(t *testing.T) {
	t.Parallel()
	malformed := shadway.NewInferenceError(shadway.InferenceMalformedResponse, "dashscope", 200, `tool call names ""`, 0, nil)
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, agent.Config{
		MaxInferencesPerWake: 3, InferenceRetryBackoff: time.Millisecond,
		PlanBackoff: time.Millisecond, MaxPlanFailures: 1,
	})
	h.planner.errs = map[int]error{}
	for i := 0; i < 20; i++ {
		h.planner.errs[i] = malformed
	}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("status = %s, want paused after the storm is broken", out.Status)
	}
	if got := h.planner.callCount(); got != 3 {
		t.Errorf("planner calls = %d, want exactly the per-wake budget of 3, not a storm", got)
	}
	var failed int
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventInferenceFailed {
			failed++
		}
	}
	if failed != 3 {
		t.Errorf("inference.failed events = %d, want 3: every call ledgered, none hidden in a step", failed)
	}
}

// TestBudgetExhaustionBacksOffThenSucceeds proves a vendor that stays down does
// not kill the mandate or storm the vendor: a wake spends its model-call budget
// on retries, backs off to a later wake, and the next one succeeds. This is the
// circuit breaker on the malformed-response storm from the postmortem.
func TestBudgetExhaustionBacksOffThenSucceeds(t *testing.T) {
	t.Parallel()
	down := shadway.NewInferenceError(shadway.InferenceTransient, "openrouter", 503, "overloaded", 0, nil)
	obs := &recordingWakeObserver{}
	plans := []agent.Plan{{}, {}, {Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref},
		agent.Config{MaxInferencesPerWake: 2, InferenceRetryBackoff: time.Millisecond, PlanBackoff: time.Millisecond},
		func(d *agent.Deps) { d.WakeObserver = obs })
	h.planner.errs = map[int]error{0: down, 1: down}
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %s, want done", out.Status)
	}
	if got := obs.trace(); got != "started > parked:sleep > started > finished:done" {
		t.Fatalf("lifecycle = %q, want a backoff sleep then success", got)
	}
	// The wake made exactly its budget of physical calls before backing off — the
	// two failures — then one more on the recovering wake.
	if got := h.planner.callCount(); got != 3 {
		t.Errorf("planner calls = %d, want 3 (two on the exhausted wake, one on recovery)", got)
	}
}

// TestPlanRecoversAfterBackoff proves a good plan on the wake after a failed one
// resets the failure run and finishes normally.
func TestPlanRecoversAfterBackoff(t *testing.T) {
	t.Parallel()
	truncated := agent.Plan{Truncated: true}
	done := agent.Plan{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}}
	h := newHarness(t, cancelTask(), []agent.Plan{truncated, done}, fixedClock{ref},
		agent.Config{PlanRetries: -1, PlanBackoff: time.Millisecond})
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %s, want done", out.Status)
	}
	if st := h.store.snapshot(); st.PlanFailures != 0 {
		t.Errorf("plan failures = %d, want reset by the successful wake", st.PlanFailures)
	}
}

// TestProgressNoteIsObservedAndCarriedIntoParks proves the narration channel:
// a plan's working note is reported as a progress wake event, is what a park
// reports as its summary, and reads back into the next prompt.
// TestModelNoteStaysPrivate proves the model's note is private working memory:
// it is carried back to the model next turn for its own continuity, but it never
// becomes a progress event or a park summary the person would see. Progress the
// person sees comes only from actions that executed.
func TestModelNoteStaysPrivate(t *testing.T) {
	t.Parallel()
	obs := &recordingWakeObserver{}
	plans := []agent.Plan{
		{
			Working: &agent.WorkingState{Plan: "Checking the network.", AwaitingNote: "the office to call back"},
			Next:    agent.Directive{Kind: agent.DirectiveSleep, After: time.Millisecond},
		},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.WakeObserver = obs
	})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	// No action ran, so there is no progress event: a note is not progress.
	if got := obs.trace(); got != "started > parked:sleep > started > finished:done" {
		t.Fatalf("lifecycle = %q, want no progress event from a note-only wake", got)
	}
	for _, e := range obs.all() {
		if e.Kind == agent.WakeProgress {
			t.Errorf("a model note must not emit a progress event: %+v", e)
		}
		if e.Kind == agent.WakeParked && e.Summary != "" {
			t.Errorf("a park must carry no model summary, got %q", e.Summary)
		}
	}
	// But the note IS carried back to the model next turn, for its own continuity.
	prompts := h.planner.seenPrompts()
	if len(prompts) < 2 || !strings.Contains(prompts[1].System, "plan: Checking the network.") || !strings.Contains(prompts[1].System, "waiting on: the office to call back") {
		t.Errorf("the next prompt must carry the model's own notes back; got system:\n%s", prompts[len(prompts)-1].System)
	}
}

// TestWakeObserverReportsSleepPark proves a timed sleep is reported as a park and
// that the next wake reports started again — working, waiting, working, done.
func TestWakeObserverReportsSleepPark(t *testing.T) {
	t.Parallel()
	obs := &recordingWakeObserver{}
	plans := []agent.Plan{
		{Next: agent.Directive{Kind: agent.DirectiveSleep, After: time.Millisecond}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.WakeObserver = obs
	})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := obs.trace(); got != "started > parked:sleep > started > finished:done" {
		t.Fatalf("lifecycle = %q, want started > parked:sleep > started > finished:done", got)
	}
}

// TestWakeObserverReportsAwaitPark proves waiting for an external event is
// reported as a park; the wait times out here, so the loop wakes and finishes.
func TestWakeObserverReportsAwaitPark(t *testing.T) {
	t.Parallel()
	obs := &recordingWakeObserver{}
	plans := []agent.Plan{
		{Next: agent.Directive{Kind: agent.DirectiveAwait, Timeout: 50 * time.Millisecond}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.WakeObserver = obs
	})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := obs.trace(); got != "started > parked:await > started > finished:done" {
		t.Fatalf("lifecycle = %q, want started > parked:await > started > finished:done", got)
	}
}

// TestWakeObserverReportsInputParkAndPausedFinish proves an input request is
// reported as a park, and that a run ending resumable-paused reports finished
// with that status — the observer distinguishes a pause from a success.
func TestWakeObserverReportsInputParkAndPausedFinish(t *testing.T) {
	t.Parallel()
	obs := &recordingWakeObserver{}
	plans := []agent.Plan{{Next: agent.Directive{
		Kind:  agent.DirectiveRequestInput,
		Input: &agent.InputRequest{Prompt: "enter the code", Timeout: 50 * time.Millisecond},
	}}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.WakeObserver = obs
	})
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused after the input request timed out", out)
	}
	if got := obs.trace(); got != "started > parked:input > finished:paused" {
		t.Fatalf("lifecycle = %q, want started > parked:input > finished:paused", got)
	}
}

func TestMaxWakesBound(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, agent.Config{MaxWakes: 3})
	// A planner that never finishes but keeps making progress: every wake executes
	// an action and says continue, so the no-progress breaker never fires and
	// MaxWakes is the bound under test.
	h.planner.whenExhausted = agent.Plan{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveContinue},
	}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusFailed {
		t.Fatalf("outcome = %+v, want failed", out)
	}
	if h.planner.callCount() != 3 {
		t.Errorf("planner calls = %d, want exactly MaxWakes (3)", h.planner.callCount())
	}
}

// TestNoProgressBreakerStopsSpinning proves the empty-turn half of the storm is
// bounded: a planner that keeps planning but runs no action and only continues
// does not re-plan at full speed forever — it backs off after MaxNoProgressWakes
// and pauses the mandate once the run reaches MaxPlanFailures.
func TestNoProgressBreakerStopsSpinning(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, agent.Config{
		MaxWakes: 50, MaxNoProgressWakes: 2, MaxPlanFailures: 4, NoProgressBackoff: time.Millisecond,
	})
	// Every wake proposes nothing and says continue: pure spin.
	h.planner.whenExhausted = agent.Plan{Next: agent.Directive{Kind: agent.DirectiveContinue}}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("status = %s, want paused (spinning planner), not the wake limit", out.Status)
	}
	// It pauses when the no-progress run reaches MaxPlanFailures (4), well under the
	// 50-wake ceiling — the breaker, not MaxWakes, stopped it.
	if got := h.planner.callCount(); got != 4 {
		t.Errorf("planner calls = %d, want 4 (paused at MaxPlanFailures, not 50)", got)
	}
	var breaks int
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventLoopNote && ev.Loop != nil && ev.Loop.Code == "no_progress" {
			breaks++
		}
	}
	if breaks == 0 {
		t.Error("want at least one no_progress loop note recorded")
	}
}

// TestPlanChangesAreNotSpinning proves a wake that only lays out or re-shapes
// the plan does not count toward the no-progress breaker: building the plan is
// the work the next wake acts on.
func TestPlanChangesAreNotSpinning(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, agent.Config{
		MaxWakes: 6, MaxNoProgressWakes: 2, MaxPlanFailures: 4, NoProgressBackoff: time.Millisecond,
	})
	// Every wake adds an item and continues, with no action.
	h.planner.whenExhausted = agent.Plan{
		Update: &agent.PlanUpdate{Add: []agent.PlanItemSpec{{Title: "look up the invoice"}}},
		Next:   agent.Directive{Kind: agent.DirectiveContinue},
	}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusFailed {
		t.Fatalf("status = %s, want failed at the wake limit, not paused by the breaker", out.Status)
	}
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventLoopNote && ev.Loop != nil && ev.Loop.Code == "no_progress" {
			t.Fatal("a wake that changed the plan was counted as no progress")
		}
	}
}

// TestPauseApprovalExecutes drives the full "one quick step" path: an over-cap
// spend pauses, a human approves out of band via a real Wake, and the approved
// action then executes exactly once.
func TestPauseApprovalExecutes(t *testing.T) {
	t.Parallel()
	overCap := shadway.ProposedAction{Name: "browser.accept_offer", Params: map[string]any{"amount_minor": float64(1000)}} // > 500 cap
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{overCap}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done after approval"}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})

	handle := h.start(t, "task-1")

	// The loop pauses and notifies; recover the resume topic from the notification
	// exactly as a real approval endpoint would.
	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no approval notification was sent")
	}
	if note.Meta["workflow_id"] != "task-1" {
		t.Errorf("notification workflow_id = %q, want task-1", note.Meta["workflow_id"])
	}
	if note.Meta["reason"] != "limit_exceeded:spend" {
		t.Errorf("notification reason = %q, want limit_exceeded:spend", note.Meta["reason"])
	}
	topic := note.Meta["resume_topic"]
	if topic == "" {
		t.Fatal("notification carried no resume_topic")
	}

	// Approve, over the real durable-notification path.
	if err := scheduler.Wake(h.rt, "task-1", topic, agent.Signal{Approved: true, Note: "ok"}); err != nil {
		t.Fatalf("Wake: %v", err)
	}

	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}

	calls := h.executor.calls()
	if len(calls) != 1 {
		t.Fatalf("executor calls = %d, want exactly 1 (the approved action)", len(calls))
	}
	if calls[0].Decision.Reason != "human_approved" || calls[0].Decision.Verdict != shadway.Allow {
		t.Errorf("approved execution decision = %+v, want human_approved allow", calls[0].Decision)
	}
	if got := h.store.snapshot().Spent; got != 1000 {
		t.Errorf("spent = %d, want 1000 counted after the approved spend", got)
	}
}

type pendingProtectedCompiler struct{ consequence *shadway.Consequence }

func (c pendingProtectedCompiler) Compile(_ context.Context, _ agent.Task, _ agent.State, p shadway.ProposedAction) (shadway.Action, error) {
	return shadway.Action{
		Name: p.Name, Params: p.Params, Consequence: c.consequence,
		PendingProtectedDisclosures: []shadway.PendingProtectedDisclosure{{
			ParamKey: "ssn", Alias: "identity_ssn",
		}},
	}, nil
}

func TestProtectedDisclosurePausesAndBindsApprovalBeforeExecution(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel", Params: map[string]any{"ssn": "identity_ssn"}}}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ActionCompiler = pendingProtectedCompiler{}
	})
	handle := h.start(t, "task-1")
	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no protected disclosure approval notification was sent")
	}
	if note.Meta["reason"] != "requirements:protected_disclosure" || note.Meta["protected_disclosures"] == "" {
		t.Fatalf("notification metadata = %+v", note.Meta)
	}
	if err := scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{
		Approved: true,
		ProtectedDisclosures: []shadway.ProtectedDisclosure{{
			ParamKey: "ssn", Alias: "identity_ssn", AuthorizationID: "pauth_1",
		}},
	}); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if _, err := handle.GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	calls := h.executor.calls()
	if len(calls) != 1 || len(calls[0].Action.ProtectedDisclosures) != 1 ||
		len(calls[0].Action.PendingProtectedDisclosures) != 0 {
		t.Fatalf("executor calls = %+v", calls)
	}
}

type blockedProtectedCompiler struct{}

func (blockedProtectedCompiler) Compile(_ context.Context, _ agent.Task, _ agent.State, p shadway.ProposedAction) (shadway.Action, error) {
	return shadway.Action{
		Name: p.Name, Params: p.Params,
		BlockedProtectedDisclosures: []shadway.BlockedProtectedDisclosure{{
			ParamKey: "protected_aliases", Alias: "account_password",
			Sink: protecteddata.SinkPhoneCounterparty, Reason: "sink_cannot_project_kind",
		}},
	}, nil
}

// A value the sink cannot protect pauses to a person with the limit spelled out,
// and no disclosure is ever bound. Approving it runs the action without the
// value, which is the only thing an approval can mean here.
func TestBlockedProtectedDisclosurePausesWithoutBindingAnyDisclosure(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel", Params: map[string]any{"protected_aliases": []any{"account_password"}}}}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ActionCompiler = blockedProtectedCompiler{}
	})
	handle := h.start(t, "task-1")
	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no notification was sent for a blocked protected disclosure")
	}
	if note.Meta["reason"] != "requirements:protected_sink_unsupported" {
		t.Fatalf("reason = %q", note.Meta["reason"])
	}
	if note.Meta["blocked_protected_disclosures"] == "" {
		t.Fatalf("notification metadata = %+v, want the blocked aliases", note.Meta)
	}
	if note.Meta["protected_disclosures"] != "" {
		t.Fatal("a blocked disclosure was offered for approval")
	}
	if err := scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{Approved: true}); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if _, err := handle.GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	calls := h.executor.calls()
	if len(calls) != 1 || len(calls[0].Action.ProtectedDisclosures) != 0 {
		t.Fatalf("executor calls = %+v, want one call carrying no disclosure", calls)
	}
}

func TestPauseApprovalCleansEphemeralInputAfterExecution(t *testing.T) {
	t.Parallel()
	cleaner := new(recordingInputCleaner)
	action := shadway.ProposedAction{
		Name: "browser.accept_offer", Params: map[string]any{"amount_minor": float64(1000)},
	}
	h := newHarnessWith(
		t,
		cancelTask(),
		[]agent.Plan{
			{Actions: []shadway.ProposedAction{action}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
			{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
		},
		fixedClock{ref},
		agent.Config{},
		func(deps *agent.Deps) { deps.EphemeralInputCleaner = cleaner },
	)
	handle := h.start(t, "task-1")
	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no approval notification was sent")
	}
	if err := scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{
		Approved: true, InputRef: "apr_opaque", ActionDigest: note.Meta["action_digest"],
	}); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if _, err := handle.GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	calls := h.executor.calls()
	if len(calls) != 1 || calls[0].EphemeralInputRef != "apr_opaque" {
		t.Fatalf("executor calls = %+v, want one call with the opaque input reference", calls)
	}
	if got := cleaner.calls(); !slices.Equal(got, []string{"apr_opaque"}) {
		t.Fatalf("cleanup calls = %v, want [apr_opaque]", got)
	}
}

func TestPauseApprovalTimeoutExpiresDurableRequest(t *testing.T) {
	t.Parallel()
	observer := new(recordingApprovalObserver)
	action := shadway.ProposedAction{
		Name: "browser.accept_offer", Params: map[string]any{"amount_minor": float64(1000)},
	}
	h := newHarnessWith(
		t,
		cancelTask(),
		[]agent.Plan{{Actions: []shadway.ProposedAction{action}}},
		fixedClock{ref},
		agent.Config{ApprovalTimeout: 50 * time.Millisecond},
		func(deps *agent.Deps) { deps.ApprovalObserver = observer },
	)
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused", out)
	}
	key, expiredAt := observer.result()
	if key == "" || !expiredAt.Equal(ref.Add(50*time.Millisecond)) {
		t.Fatalf("expiration = %q at %s", key, expiredAt)
	}
}

// TestAwaitResumesOnExternalEvent is the Phase 2 exit criterion inside the SDK:
// a task parks on DirectiveAwait and resumes because an outside system delivered
// a webhook — through the real ingress router and a real durable wake, not a
// hand-delivered signal — with the event recorded and surfaced into the next
// prompt. (The wake is sent while the workflow may still be running toward its
// Recv: DBOS buffers it, which is exactly the no-missed-events property the
// task-stable await topic buys.)
func TestAwaitResumesOnExternalEvent(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{Next: agent.Directive{Kind: agent.DirectiveAwait, Timeout: 30 * time.Second}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "handled the reply"}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})
	handle := h.start(t, "task-1")

	router, err := ingress.New(ingress.Deps{
		Correlator: staticCorrelator{taskID: "task-1", key: "thread-9"},
		Dedupe:     &memDedupe{},
		Recorder:   &memEventRecorder{},
		Waker: ingress.WakerFunc(func(taskID, topic, messageID string, sig agent.Signal) error {
			return scheduler.Wake(h.rt, taskID, topic, sig, messageID)
		}),
	})
	if err != nil {
		t.Fatalf("ingress.New: %v", err)
	}

	disp, err := router.Route(context.Background(), ingress.RawEvent{
		Provider:        "mailer",
		ProviderEventID: "evt-1",
		Capability:      "email",
		Kind:            "email.received",
		CorrelationKeys: []string{"thread-9"},
		Payload:         map[string]any{"snippet": "We can do $3.90"},
		ReceivedAt:      ref,
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if disp != ingress.DispositionRouted {
		t.Fatalf("disposition = %s, want routed", disp)
	}

	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done after the event arrived", out)
	}

	// The wake after the await must carry the event to the planner.
	prompts := h.planner.seenPrompts()
	if len(prompts) != 2 {
		t.Fatalf("planner saw %d prompts, want 2", len(prompts))
	}
	found := false
	for _, m := range prompts[1].Messages {
		if strings.Contains(m.Content, "external event: email.received") &&
			strings.Contains(m.Content, "$3.90") {
			found = true
		}
	}
	if !found {
		t.Errorf("second prompt did not surface the event; messages = %+v", prompts[1].Messages)
	}

	// And the loop recorded the observation durably.
	foundRec := false
	for _, ev := range h.recorder.all() {
		if ev.Action.Name == "" && strings.Contains(ev.Note, "external event: email.received") {
			foundRec = true
		}
	}
	if !foundRec {
		t.Error("the received event was not recorded in the loop's history")
	}
}

// fakeDeriver opens one external_reply continuation for a named action, standing
// in for the runtime deriver that reads a send receipt.
type fakeDeriver struct {
	action      string
	correlation string
	outboundID  string
	recipient   string
}

func (d fakeDeriver) Derive(a shadway.Action, _ shadway.Result) []agent.Continuation {
	if a.Name != d.action {
		return nil
	}
	return []agent.Continuation{{
		Kind:              agent.ContinuationExternalReply,
		Capability:        "mailbox",
		Correlation:       d.correlation,
		OutboundMessageID: d.outboundID,
		Recipient:         d.recipient,
	}}
}

// TestAwaitBindsToContinuationAndResumes proves the durable form of "you cannot
// wait for a reply you never sent": a successful action opens a continuation, the
// wait binds to it and parks, and the reply satisfies exactly that continuation.
func TestAwaitBindsToContinuationAndResumes(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{
			Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
			Next:    agent.Directive{Kind: agent.DirectiveAwait, Timeout: 30 * time.Second},
		},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "handled the reply"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ContinuationDeriver = fakeDeriver{
			action: "browser.cancel", correlation: "thread:thread-9",
			outboundID: "msg_out_1", recipient: "alex@brightline.example",
		}
	})
	handle := h.start(t, "task-1")

	router, err := ingress.New(ingress.Deps{
		Correlator: staticCorrelator{taskID: "task-1", key: "thread-9"},
		Dedupe:     &memDedupe{},
		Recorder:   &memEventRecorder{},
		Waker: ingress.WakerFunc(func(taskID, topic, messageID string, sig agent.Signal) error {
			return scheduler.Wake(h.rt, taskID, topic, sig, messageID)
		}),
	})
	if err != nil {
		t.Fatalf("ingress.New: %v", err)
	}
	if _, err := router.Route(context.Background(), ingress.RawEvent{
		Provider: "mailer", ProviderEventID: "evt-1", Capability: "email", Kind: "email.received",
		CorrelationKeys: []string{"thread-9"},
		Payload:         map[string]any{"message_id": "msg_in_2", "snippet": "What's this regarding?"},
		ReceivedAt:      ref,
	}); err != nil {
		t.Fatalf("Route: %v", err)
	}

	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done after the reply", out)
	}
	st := h.store.snapshot()
	if len(st.Continuations) != 1 {
		t.Fatalf("continuations = %+v, want one opened by the send", st.Continuations)
	}
	if st.Continuations[0].Status != agent.ContinuationSatisfied || st.Continuations[0].SatisfiedBy != "msg_in_2" {
		t.Errorf("continuation = %+v, want satisfied by the inbound reply", st.Continuations[0])
	}
}

// TestAwaitRefusedWhenActionBlocked proves the gate fires with the deriver wired:
// a denied action opens no continuation, so the wait it asked for is refused and
// the loop re-plans instead of parking on a reply that will never come.
func TestAwaitRefusedWhenActionBlocked(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{
			Actions: []shadway.ProposedAction{{Name: "browser.delete_account"}}, // not in the allow set
			Next:    agent.Directive{Kind: agent.DirectiveAwait, Timeout: 30 * time.Second},
		},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "reconsidered"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ContinuationDeriver = fakeDeriver{action: "browser.cancel", correlation: "thread:x"}
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done (re-planned, not parked forever)", out)
	}
	if got := len(h.store.snapshot().Continuations); got != 0 {
		t.Errorf("continuations = %d, want 0: a denied action opens none", got)
	}
	var refused bool
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventLoopNote && ev.Loop != nil && ev.Loop.Code == "await_refused" {
			refused = true
		}
	}
	if !refused {
		t.Error("want an await_refused note; a blocked action cannot open a wait")
	}
}

// operationDeriver opens a ContinuationOperation from a placement receipt, the
// same shape runtimeadapt.ContinuationDeriver produces in production. It opens
// nothing for an inline action, so a wait exists only where a real operation was
// placed.
type operationDeriver struct{}

func (operationDeriver) Derive(_ shadway.Action, result shadway.Result) []agent.Continuation {
	if result.Operation == nil || result.Operation.ID == "" {
		return nil
	}
	return []agent.Continuation{{
		Kind:        agent.ContinuationOperation,
		Correlation: "operation:" + result.Operation.ID,
		OperationID: result.Operation.ID,
	}}
}

// fakeOperations is a test OperationReader: it returns canned snapshots by id and
// records CancelAll calls, standing in for the operation runtime.
type fakeOperations struct {
	mu       sync.Mutex
	snaps    map[string]agent.OperationSnapshot
	canceled []string
}

func (f *fakeOperations) Snapshots(_ context.Context, ids []string) ([]agent.OperationSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []agent.OperationSnapshot
	for _, id := range ids {
		if s, ok := f.snaps[id]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeOperations) CancelAll(_ context.Context, taskID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canceled = append(f.canceled, taskID)
	return nil
}

func (f *fakeOperations) canceledTasks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.canceled)
}

// placementResult is an executor result for a placement-mode action: OK means
// the placement succeeded, and Operation carries the durable operation's id.
func placementResult(opID, kind string) shadway.Result {
	return shadway.Result{
		OK:        true,
		Proof:     "operation://" + opID,
		Operation: &shadway.OperationPlacement{ID: opID, Kind: kind, Status: "queued"},
	}
}

// waitForPrompts blocks until the planner has seen at least n prompts, so a test
// can order two wakes without racing the workflow.
func waitForPrompts(t *testing.T, h *harness, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.planner.seenPrompts()) >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("planner never reached %d prompts (saw %d)", n, len(h.planner.seenPrompts()))
}

func promptSystemAt(prompts []shadway.Prompt, i int) string {
	if i < len(prompts) {
		return prompts[i].System
	}
	return ""
}

// routeOperationWake delivers one operation wake to a parked task through the
// real ingress router and a real durable wake, mirroring the runtime's delivery
// sweep. kind is the operation wake kind ("operation.completed", ...); the
// payload names the operation so the parent can match it to its wait.
func routeOperationWake(t *testing.T, h *harness, taskID, evtID, opID, kind string) {
	t.Helper()
	router, err := ingress.New(ingress.Deps{
		Correlator: staticCorrelator{taskID: taskID, key: "operation:" + opID},
		Dedupe:     &memDedupe{},
		Recorder:   &memEventRecorder{},
		Waker: ingress.WakerFunc(func(taskID, topic, messageID string, sig agent.Signal) error {
			return scheduler.Wake(h.rt, taskID, topic, sig, messageID)
		}),
	})
	if err != nil {
		t.Fatalf("ingress.New: %v", err)
	}
	if _, err := router.Route(context.Background(), ingress.RawEvent{
		Provider: "operation", ProviderEventID: evtID, Capability: "operation", Kind: kind,
		CorrelationKeys: []string{"operation:" + opID},
		Payload:         map[string]any{"operation": opID, "kind": kind},
		ReceivedAt:      ref,
	}); err != nil {
		t.Fatalf("Route: %v", err)
	}
}

// TestPlacementOpensOperationAndTerminalWakeSatisfies is the happy path of the
// parent side: a placement-mode action opens a durable operation (booked as
// operation.opened, with an OperationRef and an operation wait), and only the
// operation's terminal wake satisfies that wait. The terminal snapshot renders
// once, then the ref is dropped so the parent stops carrying a finished op.
func TestPlacementOpensOperationAndTerminalWakeSatisfies(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{
			Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
			Next:    agent.Directive{Kind: agent.DirectiveAwait, Timeout: 30 * time.Second},
		},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "the operation finished"}},
	}
	ops := &fakeOperations{snaps: map[string]agent.OperationSnapshot{
		"op_1": {ID: "op_1", Kind: "browser.run", Status: "completed", Outcome: "subscription cancelled"},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ContinuationDeriver = operationDeriver{}
		d.Operations = ops
	})
	h.executor.result = placementResult("op_1", "browser.run")

	handle := h.start(t, "task-1")
	routeOperationWake(t, h, "task-1", "evt-done", "op_1", "operation.completed")

	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done after the operation's terminal wake", out)
	}

	// The placement is booked as operation.opened, not action.executed.
	var opened bool
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventOperationOpened && ev.Action.Name == "browser.cancel" {
			opened = true
		}
	}
	if !opened {
		t.Error("placement was not recorded as operation.opened")
	}

	st := h.store.snapshot()
	if len(st.Continuations) != 1 {
		t.Fatalf("continuations = %+v, want one operation wait", st.Continuations)
	}
	c := st.Continuations[0]
	if c.Kind != agent.ContinuationOperation || c.Status != agent.ContinuationSatisfied || c.SatisfiedBy != "op_1" {
		t.Errorf("continuation = %+v, want an operation wait satisfied by op_1", c)
	}
	if len(st.Operations) != 0 {
		t.Errorf("operations = %+v, want empty: a terminal operation is dropped once folded in", st.Operations)
	}

	// The resume wake showed the operation's terminal outcome to the planner.
	prompts := h.planner.seenPrompts()
	if len(prompts) < 2 {
		t.Fatalf("planner saw %d prompts, want at least 2", len(prompts))
	}
	if !strings.Contains(prompts[1].System, "Operations in flight") ||
		!strings.Contains(prompts[1].System, "subscription cancelled") {
		t.Errorf("resume prompt did not render the operation outcome; system = %q", prompts[1].System)
	}
}

// TestOperationNeedWakeLeavesWaitOpen proves a non-terminal wake wakes the
// planner without ending the wait: an input-required wake surfaces the need and
// re-parks on the same operation, and only the later terminal wake finishes it.
func TestOperationNeedWakeLeavesWaitOpen(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{
			Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
			Next:    agent.Directive{Kind: agent.DirectiveAwait, Timeout: 30 * time.Second},
		},
		{Next: agent.Directive{Kind: agent.DirectiveAwait, Timeout: 30 * time.Second}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "the operation finished"}},
	}
	ops := &fakeOperations{snaps: map[string]agent.OperationSnapshot{
		"op_1": {
			ID: "op_1", Kind: "browser.run", Status: "waiting_input", Phase: "otp",
			Progress: "reached the login step",
			Needs:    []agent.OperationNeed{{Kind: agent.OperationNeedInput, NeedID: "ned_1", Summary: "one-time code"}},
		},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ContinuationDeriver = operationDeriver{}
		d.Operations = ops
	})
	h.executor.result = placementResult("op_1", "browser.run")

	handle := h.start(t, "task-1")
	// The need wake wakes the planner; then the terminal wake finishes the run.
	// Both land on the task-stable await topic and DBOS buffers them in order.
	routeOperationWake(t, h, "task-1", "evt-need", "op_1", "operation.input_required")
	// Wait for the planner to re-plan on the need before the terminal arrives, so
	// the two wakes are observed as distinct turns rather than collapsing.
	waitForPrompts(t, h, 2)
	// The operation answered its need and finished; snapshot now terminal.
	ops.mu.Lock()
	ops.snaps["op_1"] = agent.OperationSnapshot{ID: "op_1", Kind: "browser.run", Status: "completed", Outcome: "done"}
	ops.mu.Unlock()
	routeOperationWake(t, h, "task-1", "evt-done", "op_1", "operation.completed")

	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done only after the terminal wake", out)
	}

	// The need wake's prompt surfaced the open ask to the planner.
	prompts := h.planner.seenPrompts()
	if len(prompts) < 2 || !strings.Contains(prompts[1].System, "needs input (ned_1): one-time code") {
		t.Errorf("need wake did not surface the operation need; prompt = %q", promptSystemAt(prompts, 1))
	}

	// The wait was satisfied by the terminal wake, never the need wake.
	st := h.store.snapshot()
	if len(st.Continuations) != 1 || st.Continuations[0].Status != agent.ContinuationSatisfied {
		t.Fatalf("continuation = %+v, want satisfied exactly once", st.Continuations)
	}
}

// TestFinishCancelsOpenOperations proves a run that ends for good cancels the
// operations still driving on its behalf, so no loop driver keeps running with
// no parent to hear it.
func TestFinishCancelsOpenOperations(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done, cancel the rest"},
	}}
	ops := &fakeOperations{snaps: map[string]agent.OperationSnapshot{}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ContinuationDeriver = operationDeriver{}
		d.Operations = ops
	})
	h.executor.result = placementResult("op_1", "browser.run")

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}
	if got := ops.canceledTasks(); len(got) != 1 || got[0] != "task-1" {
		t.Errorf("CancelAll calls = %v, want one for task-1", got)
	}
}

// TestPausedFinishKeepsOperations proves a resumable pause does NOT cancel open
// operations: a paused run may resume and its operations should keep running
// until a human decides.
func TestPausedFinishKeepsOperations(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{
			Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
			Next:    agent.Directive{Kind: agent.DirectiveContinue},
		},
		{Next: agent.Directive{
			Kind:  agent.DirectiveRequestInput,
			Input: &agent.InputRequest{Prompt: "code?", Timeout: 200 * time.Millisecond},
		}},
	}
	ops := &fakeOperations{snaps: map[string]agent.OperationSnapshot{
		"op_1": {ID: "op_1", Kind: "browser.run", Status: "running", Progress: "still working"},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ContinuationDeriver = operationDeriver{}
		d.Operations = ops
	})
	h.executor.result = placementResult("op_1", "browser.run")

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused (resumable)", out)
	}
	if got := ops.canceledTasks(); len(got) != 0 {
		t.Errorf("CancelAll calls = %v, want none: a paused run keeps its operations", got)
	}
}

// successTask is cancelTask plus a machine-checkable success criterion: the
// subscription must be VERIFIED cancelled for a DirectiveDone to be honored.
func successTask() agent.Task {
	task := cancelTask()
	task.Mandate.Success = []shadway.Constraint{{Key: "subscription_status", OneOf: []any{"cancelled"}}}
	return task
}

// TestDoneMeetsSuccessCriteria: a reconciliation verifies the effect, so the
// criterion's fact is present and verified when the planner declares done — the
// claim survives the cross-check and the run ends StatusDone.
func TestDoneMeetsSuccessCriteria(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "cancelled"},
	}}
	h := newHarness(t, successTask(), plans, fixedClock{ref}, agent.Config{})
	// The executor's outcome carries a confirming observation, which the loop writes
	// into world state as a verified fact before the same wake's DirectiveDone.
	h.executor.observation = &shadway.Observation{
		Status:   shadway.ObservationConfirmed,
		Evidence: "portal/receipt.png",
		Output:   map[string]any{"subscription_status": "cancelled"},
	}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done — the criterion was verified-met", out)
	}
	if got := h.store.snapshot().Status; got != agent.StatusDone {
		t.Errorf("persisted status = %s, want done", got)
	}
}

// TestDoneWithUnmetSuccessCriteriaIsDiscrepancy is the safety net: the planner
// claims done, but nothing verified the subscription is cancelled, so the claim
// is refused. The run ends StatusFailed (never StatusDone) with the discrepancy
// recorded — a non-success can never be booked as a win on the model's word.
func TestDoneWithUnmetSuccessCriteriaIsDiscrepancy(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "claims cancelled"},
	}}
	h := newHarness(t, successTask(), plans, fixedClock{ref}, agent.Config{})
	// The action "succeeds" at the transport level but produces no verifying
	// observation, so the criterion's fact is never verified.
	h.executor.result = shadway.Result{OK: true}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusFailed {
		t.Fatalf("outcome = %+v, want failed — an unverified 'done' must not read as success", out)
	}
	if !strings.Contains(out.Summary, "success criteria unmet") ||
		!strings.Contains(out.Summary, "subscription_status") {
		t.Errorf("summary = %q, want the unmet-criteria discrepancy", out.Summary)
	}
	if got := h.store.snapshot().Status; got != agent.StatusFailed {
		t.Errorf("persisted status = %s, want failed", got)
	}
	// The discrepancy is recorded, not swallowed.
	found := false
	for _, ev := range h.recorder.all() {
		if strings.Contains(ev.Note, "done rejected") && strings.Contains(ev.Note, "missing") {
			found = true
		}
	}
	if !found {
		t.Errorf("the discrepancy was not recorded in history: %+v", h.recorder.all())
	}
}

func TestActionPolicyUsesFreshTimeAfterPlanning(t *testing.T) {
	t.Parallel()
	task := cancelTask()
	task.Mandate.Limits.PerCapability = []shadway.CapabilityLimit{{
		Capability: "browser",
		Quiet: &shadway.QuietHours{
			StartMinute: 12 * 60,
			EndMinute:   12*60 + 1,
			TimeZone:    "UTC",
		},
	}}
	clock := &sequenceClock{times: []time.Time{ref, ref.Add(2 * time.Minute)}}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarness(t, task, plans, clock, agent.Config{})
	if _, err := h.start(t, task.ID).GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := len(h.executor.calls()); got != 0 {
		t.Fatalf("executor calls = %d, want 0 after quiet-hours window closed", got)
	}
	// Fresh time is what denies here: at the stale planning time (12:00) the window
	// is open and the action would run, so a single recorded denial proves the
	// gateway re-evaluated at the fresh action time (12:02). The window next reopens
	// tomorrow, past this mandate's ref+1h expiry, so platform admission does not
	// park a run it can never satisfy: it surfaces the terminal authority denial.
	events := h.recorder.all()
	if len(events) != 1 || events[0].Decision.Reason != "authority_limit_exceeded" {
		t.Fatalf("events = %+v, want a fresh-time denial the mandate can never outlast", events)
	}
}

// TestAdmissionRateLimitDefersThenReAdmits is Phase 3's exit criterion at the loop
// level: an action over its capability rate is not surfaced as a denial the model
// must re-propose. The loop parks (waiting_external), waits the window out, and
// re-admits the SAME action (twice here) then executes it once. Crucially it
// does all this inside one wake, so 400 such deferrals could not exhaust MaxWakes:
// the run finishes with MaxWakes set to 1, the planner is asked exactly once, and
// the deferrals land in the ledger without ever reaching the planner's prompt.
func TestAdmissionRateLimitDefersThenReAdmits(t *testing.T) {
	t.Parallel()
	task := cancelTask() // mandate expires at ref+1h, far past every clock read below
	task.Mandate.Limits.PerCapability = []shadway.CapabilityLimit{{
		Capability:   "browser",
		MaxPerWindow: 1,
		Window:       40 * time.Millisecond,
	}}
	// The clock: wake-top and the action both read ref (one action already sits in
	// the window, so admission is denied); the first re-admit at +20ms is still in
	// the window (denied again); the second at +50ms has cleared it (allowed).
	clock := &sequenceClock{times: []time.Time{ref, ref, ref.Add(20 * time.Millisecond), ref.Add(50 * time.Millisecond)}}
	obs := &recordingWakeObserver{}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarnessWith(t, task, plans,
		clock, agent.Config{MaxWakes: 1, AdmissionWaitFloor: time.Millisecond}, func(d *agent.Deps) {
			d.WakeObserver = obs
		})
	// One action already sits in the rolling window, so the first admission is over
	// rate and must wait for it to age out.
	h.store.state = agent.State{CapabilityActions: map[string][]time.Time{"browser": {ref}}}

	out, err := h.start(t, task.ID).GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done: a deferred action must not fail the run", out)
	}
	if calls := h.executor.calls(); len(calls) != 1 {
		t.Fatalf("executor calls = %d, want exactly 1 (the same action executes once after the wait)", len(calls))
	}
	// The planner was asked once and never again: the deferral did not re-propose.
	if got := len(h.planner.seenPrompts()); got != 1 {
		t.Fatalf("planner prompts = %d, want 1 (a deferral must never re-plan)", got)
	}
	// Both parks are on the admission topic and reported as waiting_external, and no
	// WakeStarted sits between them: the wait never rewound to the top of a wake.
	if got := obs.trace(); got != "started > parked:admission > parked:admission > progress > finished:done" {
		t.Fatalf("lifecycle = %q, want two admission parks inside one wake", got)
	}
	// Each park is ledgered as loop.deferred, and none of it reaches the planner's
	// transcript (that is what waiting the window out buys over surfacing a denial).
	var deferrals int
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventLoopNote && ev.Loop != nil && ev.Loop.Code == "loop.deferred" {
			deferrals++
		}
	}
	if deferrals != 2 {
		t.Errorf("loop.deferred entries = %d, want 2", deferrals)
	}
	for _, ev := range h.store.snapshot().History {
		if ev.Loop != nil && ev.Loop.Code == "loop.deferred" {
			t.Error("a deferral leaked into replay history; the planner must never see it")
		}
	}
}

// TestAdmissionDenialPastMandateExpiryIsTerminal proves the loop does not park a
// run it can never satisfy: when the window would reopen only after the mandate is
// gone, admission does not wait. It surfaces a spent-authority denial the planner
// sees (as a lifetime cap is surfaced today), never runs the action, and never
// parks.
func TestAdmissionDenialPastMandateExpiryIsTerminal(t *testing.T) {
	t.Parallel()
	task := cancelTask() // mandate expires at ref+1h
	// A 2h window with one action already in it: the rate reopens at ref+2h, an hour
	// past expiry, so no wait can authorize the action.
	task.Mandate.Limits.PerCapability = []shadway.CapabilityLimit{{
		Capability:   "browser",
		MaxPerWindow: 1,
		Window:       2 * time.Hour,
	}}
	obs := &recordingWakeObserver{}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "reconsidered"},
	}}
	h := newHarnessWith(t, task, plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.WakeObserver = obs
	})
	h.store.state = agent.State{CapabilityActions: map[string][]time.Time{"browser": {ref}}}

	if _, err := h.start(t, task.ID).GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if calls := h.executor.calls(); len(calls) != 0 {
		t.Fatalf("executor calls = %d, want 0 (an unsatisfiable authority denial never runs)", len(calls))
	}
	if strings.Contains(obs.trace(), "parked:admission") {
		t.Errorf("run parked on an admission it can never satisfy: %q", obs.trace())
	}
	events := h.recorder.all()
	if len(events) != 1 || events[0].Kind != agent.EventActionDenied ||
		events[0].Decision.Reason != "authority_limit_exceeded" {
		t.Fatalf("events = %+v, want one authority_limit_exceeded denial", events)
	}
}

// TestEffectAdmissionDeferParksThenExecutes is Phase 4's exit criterion at the loop
// level. Unlike a gateway temporal denial (waited out before execution), an
// effect-layer platform limit is only known when the executor runs: it defers by
// returning a DeferUntil, having run and charged nothing. The loop parks
// (waiting_external), waits the window out, and re-attempts the SAME action with the
// SAME idempotency key, all inside one wake, so the run finishes with MaxWakes set
// to 1, the planner is asked exactly once, and the deferrals never reach the model.
func TestEffectAdmissionDeferParksThenExecutes(t *testing.T) {
	t.Parallel()
	task := cancelTask() // mandate expires at ref+1h, far past every defer below
	clock := &sequenceClock{times: []time.Time{ref, ref, ref.Add(20 * time.Millisecond), ref.Add(50 * time.Millisecond)}}
	obs := &recordingWakeObserver{}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarnessWith(t, task, plans,
		clock, agent.Config{MaxWakes: 1, AdmissionWaitFloor: time.Millisecond}, func(d *agent.Deps) {
			d.WakeObserver = obs
		})
	// The effect layer defers the first two attempts, then admits: both windows fall
	// well before the mandate expires, so the loop waits rather than fails.
	h.executor.deferUntil = []time.Time{ref.Add(20 * time.Millisecond), ref.Add(40 * time.Millisecond)}

	out, err := h.start(t, task.ID).GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done: a deferred effect must not fail the run", out)
	}
	// The executor was invoked three times (two defers, then the real run), every
	// time with the same idempotency key: it is one logical effect re-admitted, never
	// a new one.
	calls := h.executor.calls()
	if len(calls) != 3 {
		t.Fatalf("executor calls = %d, want 3 (two deferred attempts then one execution)", len(calls))
	}
	if calls[0].IdempotencyKey != calls[2].IdempotencyKey || calls[0].IdempotencyKey == "" {
		t.Fatalf("idempotency keys diverged across attempts (%q vs %q); a re-admit must be the same effect",
			calls[0].IdempotencyKey, calls[2].IdempotencyKey)
	}
	if got := len(h.planner.seenPrompts()); got != 1 {
		t.Fatalf("planner prompts = %d, want 1 (a deferral must never re-plan)", got)
	}
	if got := obs.trace(); got != "started > parked:admission > parked:admission > progress > finished:done" {
		t.Fatalf("lifecycle = %q, want two admission parks inside one wake", got)
	}
	var deferrals int
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventLoopNote && ev.Loop != nil && ev.Loop.Code == "loop.deferred" {
			deferrals++
		}
	}
	if deferrals != 2 {
		t.Errorf("loop.deferred entries = %d, want 2", deferrals)
	}
	for _, ev := range h.store.snapshot().History {
		if ev.Loop != nil && ev.Loop.Code == "loop.deferred" {
			t.Error("a deferral leaked into replay history; the planner must never see it")
		}
	}
}

// TestEffectAdmissionDeferPastMandateExpiryIsTerminal proves the loop does not park
// an effect it can never admit: a deferral whose window falls past the mandate's
// expiry is not waited out. The action resolves as an authority_limit_exceeded
// failure the planner reads, and the effect is attempted only the once.
func TestEffectAdmissionDeferPastMandateExpiryIsTerminal(t *testing.T) {
	t.Parallel()
	task := cancelTask() // mandate expires at ref+1h
	h := newHarness(t, task, []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "reconsidered"},
	}}, fixedClock{ref}, agent.Config{})
	// The effect defers to two hours out, an hour past the mandate's expiry: no wait
	// can admit it.
	h.executor.deferUntil = []time.Time{ref.Add(2 * time.Hour)}

	if _, err := h.start(t, task.ID).GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	calls := h.executor.calls()
	if len(calls) != 1 {
		t.Fatalf("executor calls = %d, want 1 (the deferring attempt, then no park)", len(calls))
	}
	var executed *agent.Event
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventActionExecuted {
			e := ev
			executed = &e
		}
	}
	if executed == nil || executed.Result == nil || executed.Result.OK ||
		executed.Result.Err != "authority_limit_exceeded" {
		t.Fatalf("executed event = %+v, want a failed authority_limit_exceeded result", executed)
	}
}

func TestApprovalDoesNotOutliveMandate(t *testing.T) {
	t.Parallel()
	task := cancelTask()
	task.Mandate.Escalation = shadway.Escalation{SpendAboveMinor: 100}
	action := shadway.ProposedAction{Name: "browser.accept_offer", Params: map[string]any{"amount_minor": float64(200)}}
	clock := &sequenceClock{times: []time.Time{ref, ref, task.Mandate.ExpiresAt.Add(time.Minute)}}
	h := newHarness(t, task, []agent.Plan{{
		Actions: []shadway.ProposedAction{action},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}, clock, agent.Config{})
	handle := h.start(t, task.ID)
	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no escalation notification was sent")
	}
	if err := scheduler.Wake(h.rt, task.ID, note.Meta["resume_topic"], agent.Signal{Approved: true}); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if _, err := handle.GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := len(h.executor.calls()); got != 0 {
		t.Fatalf("executor calls = %d, want 0 after mandate expiry", got)
	}
	events := h.recorder.all()
	if len(events) != 1 || events[0].Decision.Reason != "mandate_expired" {
		t.Fatalf("events = %+v, want post-approval expiry denial", events)
	}
}

func TestRefutedExecutionAdvancesFailureEscalation(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})
	h.executor.result = shadway.Result{OK: true}
	h.executor.observation = &shadway.Observation{Status: shadway.ObservationRefuted}
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := h.store.snapshot().ConsecutiveFailures; got != 1 {
		t.Fatalf("ConsecutiveFailures = %d, want 1 for a refuted effect", got)
	}
}

func TestRollingHistoryPrunesExpiredTimestamps(t *testing.T) {
	t.Parallel()
	task := cancelTask()
	task.Mandate.ExpiresAt = ref.Add(10 * time.Hour)
	task.Mandate.Limits.PerCapability = []shadway.CapabilityLimit{{
		Capability:   "browser",
		MaxPerWindow: 100,
		Window:       time.Hour,
	}}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}, {Name: "browser.cancel"}, {Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	clock := &sequenceClock{times: []time.Time{ref, ref, ref.Add(2 * time.Hour), ref.Add(4 * time.Hour)}}
	h := newHarness(t, task, plans, clock, agent.Config{})
	if _, err := h.start(t, task.ID).GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	state := h.store.snapshot()
	if got := len(state.CapabilityActions["browser"]); got != 1 {
		t.Fatalf("rolling timestamps = %d, want only the current-window entry", got)
	}
	if state.CapabilityActionCounts != nil {
		t.Fatalf("lifetime count allocated without a lifetime limit: %+v", state.CapabilityActionCounts)
	}
}

// TestQuietHoursDeniesOffHours: an action outside its capability's allowed window
// is denied structurally and never reaches the executor. The allowed window here
// (14:00–17:00) next opens past this mandate's ref+1h expiry, so platform
// admission does not park a run it can never satisfy: it surfaces the terminal
// authority denial. The park-then-execute path, where a window reopens within the
// mandate's life, is covered by TestAdmissionRateLimitDefersThenReAdmits.
func TestQuietHoursDeniesOffHours(t *testing.T) {
	t.Parallel()
	task := cancelTask() // mandate expires at ref+1h (13:00)
	// Allowed window 14:00–17:00; the fixed clock is 12:00, so a browser action is
	// off-hours and the window will not reopen before the mandate expires.
	task.Mandate.Limits.PerCapability = []shadway.CapabilityLimit{
		{Capability: "browser", Quiet: &shadway.QuietHours{StartMinute: 840, EndMinute: 1020, TimeZone: "UTC"}},
	}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarness(t, task, plans, fixedClock{ref}, agent.Config{})

	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if calls := h.executor.calls(); len(calls) != 0 {
		t.Errorf("executor was called %d times off-hours; want 0", len(calls))
	}
	evs := h.recorder.all()
	if len(evs) != 1 || evs[0].Decision.Verdict != shadway.Deny || evs[0].Decision.Reason != "authority_limit_exceeded" {
		t.Fatalf("recorded events = %+v, want one terminal authority denial", evs)
	}
}

// TestEscalationSpendPausesAndApproves: a spend under the hard cap but over the
// soft escalation threshold pauses for a human, and the approved action then
// executes — the "ask before X" layer driven end to end.
func TestEscalationSpendPausesAndApproves(t *testing.T) {
	t.Parallel()
	task := cancelTask() // hard cap 500
	task.Mandate.Escalation = shadway.Escalation{SpendAboveMinor: 100}
	// 200 is under the 500 cap but over the 100 "check with me" line.
	offer := shadway.ProposedAction{Name: "browser.accept_offer", Params: map[string]any{"amount_minor": float64(200)}}
	plans := []agent.Plan{{Actions: []shadway.ProposedAction{offer}, Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}}}
	h := newHarness(t, task, plans, fixedClock{ref}, agent.Config{})
	handle := h.start(t, "task-1")

	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no escalation notification was sent")
	}
	if note.Meta["reason"] != "escalate:spend_threshold" {
		t.Errorf("notification reason = %q, want escalate:spend_threshold", note.Meta["reason"])
	}
	if err := scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{Approved: true, Note: "ok"}); err != nil {
		t.Fatalf("Wake: %v", err)
	}

	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}
	calls := h.executor.calls()
	if len(calls) != 1 || calls[0].Decision.Reason != "human_approved" {
		t.Fatalf("executor calls = %+v, want one human-approved execution", calls)
	}
	if got := h.store.snapshot().Spent; got != 200 {
		t.Errorf("spent = %d, want 200 counted after the approved spend", got)
	}
}

func TestApprovalNotificationRedactsNonPublicArguments(t *testing.T) {
	t.Parallel()
	task := cancelTask()
	task.Mandate.Escalation = shadway.Escalation{SpendAboveMinor: 100}
	action := shadway.ProposedAction{
		Name:   "browser.accept_offer",
		Params: map[string]any{"amount_minor": float64(200), "public_id": "offer-1"},
	}
	// Param labels are runtime-stamped by the compiler, not settable on a
	// proposal, so a stub compiler supplies the private label the redaction under
	// test depends on.
	labels := map[string]shadway.SecurityLabel{
		"amount_minor": {Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPrivate},
	}
	h := newHarnessWith(t, task, []agent.Plan{{
		Actions: []shadway.ProposedAction{action},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ActionCompiler = stampingCompiler{labels: labels}
	})
	handle := h.start(t, task.ID)
	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no approval notification was sent")
	}
	var publicAction struct {
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(note.Meta["action"]), &publicAction); err != nil {
		t.Fatal(err)
	}
	if publicAction.Arguments["amount_minor"] != "[redacted]" ||
		publicAction.Arguments["public_id"] != "offer-1" {
		t.Fatalf("public approval arguments = %+v", publicAction.Arguments)
	}
	if err := scheduler.Wake(h.rt, task.ID, note.Meta["resume_topic"], agent.Signal{
		Approved: true, ActionDigest: strings.Repeat("0", 64),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.GetResult(); err != nil {
		t.Fatal(err)
	}
	if len(h.executor.calls()) != 0 {
		t.Fatal("action executed despite approval binding mismatch")
	}
	events := h.recorder.all()
	if len(events) != 1 || events[0].Decision.Reason != "approval_binding_mismatch" {
		t.Fatalf("events = %+v, want binding mismatch denial", events)
	}
}

// TestConsecutiveFailuresEscalates: with a failure run already at the threshold
// (pre-seeded, standing in for prior failing wakes), the next action is paused for
// a human before the run keeps flailing.
func TestConsecutiveFailuresEscalates(t *testing.T) {
	t.Parallel()
	task := cancelTask()
	task.Mandate.Escalation = shadway.Escalation{ConsecutiveFailures: 2}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarness(t, task, plans, fixedClock{ref}, agent.Config{})
	// Two failures already stand behind us — the escalation should fire on the next
	// action, before it runs.
	h.store.state = agent.State{ConsecutiveFailures: 2}
	handle := h.start(t, "task-1")

	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no escalation notification was sent")
	}
	if note.Meta["reason"] != "escalate:consecutive_failures" {
		t.Errorf("notification reason = %q, want escalate:consecutive_failures", note.Meta["reason"])
	}
	// Approve so the run can finish; the executed success also resets the run.
	if err := scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{Approved: true}); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}
	if got := h.store.snapshot().ConsecutiveFailures; got != 0 {
		t.Errorf("consecutive failures = %d after a success, want reset to 0", got)
	}
}

// staticCorrelator resolves every event to one fixed task, standing in for the
// app's outbound-interaction lookup.
type staticCorrelator struct{ taskID, key string }

func (c staticCorrelator) Correlate(context.Context, string, []string) (string, string, error) {
	return c.taskID, c.key, nil
}

// memDedupe is the claim/complete/release inbox for the integration test.
type memDedupe struct {
	mu     sync.Mutex
	states map[struct{ provider, eventID string }]ingress.Claim
	next   int
}

func (d *memDedupe) Claim(_ context.Context, provider, eventID string) (ingress.Claim, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.states == nil {
		d.states = map[struct{ provider, eventID string }]ingress.Claim{}
	}
	key := struct{ provider, eventID string }{provider, eventID}
	if claim, ok := d.states[key]; ok {
		return ingress.Claim{State: claim.State}, nil
	}
	d.next++
	token := "lease-" + strconv.Itoa(d.next)
	d.states[key] = ingress.Claim{State: ingress.ClaimBusy, Token: token}
	return ingress.Claim{State: ingress.ClaimAcquired, Token: token}, nil
}

func (d *memDedupe) Complete(_ context.Context, provider, eventID, token string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := struct{ provider, eventID string }{provider, eventID}
	if current := d.states[key]; current.State != ingress.ClaimBusy || current.Token != token {
		return errors.New("complete without lease")
	}
	d.states[key] = ingress.Claim{State: ingress.ClaimCompleted}
	return nil
}

func (d *memDedupe) Release(_ context.Context, provider, eventID, token string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := struct{ provider, eventID string }{provider, eventID}
	if current := d.states[key]; current.State == ingress.ClaimBusy && current.Token == token {
		delete(d.states, key)
	}
	return nil
}

// memEventRecorder discards nothing and asserts nothing — the router requires a
// recorder, and the ledger-side proof lives in the ingress package's own tests.
type memEventRecorder struct {
	mu     sync.Mutex
	events []shadway.ExternalEvent
	seen   map[struct{ provider, eventID string }]struct{}
}

func (r *memEventRecorder) Record(_ context.Context, ev shadway.ExternalEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ev.Provider == "" || ev.ProviderEventID == "" {
		return errors.New("memEventRecorder: provider event identity is required")
	}
	if r.seen == nil {
		r.seen = make(map[struct{ provider, eventID string }]struct{})
	}
	key := struct{ provider, eventID string }{ev.Provider, ev.ProviderEventID}
	if _, duplicate := r.seen[key]; duplicate {
		return nil
	}
	r.seen[key] = struct{}{}
	r.events = append(r.events, ev)
	return nil
}

// spyCompiler wraps the default compiler and records what the loop hands it:
// the trigger of every wake and a snapshot of the state. It is how the tests
// below see the loop from the compiler's seat.
type spyCompiler struct {
	mu       sync.Mutex
	triggers []agent.Trigger
	states   []agent.State
}

func (c *spyCompiler) Compile(task agent.Task, st agent.State, trigger agent.Trigger) (shadway.Prompt, error) {
	c.mu.Lock()
	c.triggers = append(c.triggers, trigger)
	c.states = append(c.states, st)
	c.mu.Unlock()
	return agent.DefaultCompiler{}.Compile(task, st, trigger)
}

func (c *spyCompiler) seen() ([]agent.Trigger, []agent.State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.triggers), slices.Clone(c.states)
}

// recordingContextRecorder captures every CompiledContext the loop persists.
type recordingContextRecorder struct {
	mu       sync.Mutex
	contexts []agent.CompiledContext
	seen     map[string]struct{}
}

func (r *recordingContextRecorder) RecordContext(_ context.Context, cc agent.CompiledContext) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cc.ID == "" {
		return errors.New("recordingContextRecorder: context ID is required")
	}
	if r.seen == nil {
		r.seen = make(map[string]struct{})
	}
	if _, duplicate := r.seen[cc.ID]; duplicate {
		return nil
	}
	r.seen[cc.ID] = struct{}{}
	r.contexts = append(r.contexts, cc)
	return nil
}

func (r *recordingContextRecorder) all() []agent.CompiledContext {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.contexts)
}

// TestCompilerSeesTriggersAndLayeredState drives one run through every
// non-terminal wake cause — initial, timer (sleep), event (await satisfied),
// input (request satisfied) — with a custom compiler and a context recorder
// wired, and asserts the loop's whole Phase 3 contract:
//
//   - the compiler is called once per wake with the right Trigger kind, the
//     event trigger carrying its signal;
//   - the model-written WorkingState update from wake 0 is visible in the
//     state handed to every later compile;
//   - the ContextRecorder receives one CompiledContext per planning step,
//     matching what the compiler produced.
func TestCompilerSeesTriggersAndLayeredState(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{
			Working: &agent.WorkingState{Plan: "cancel via portal", AwaitingNote: ""},
			Next:    agent.Directive{Kind: agent.DirectiveSleep, After: 50 * time.Millisecond},
		},
		{Next: agent.Directive{Kind: agent.DirectiveAwait, Timeout: 30 * time.Second}},
		{Next: agent.Directive{
			Kind:  agent.DirectiveRequestInput,
			Input: &agent.InputRequest{Prompt: "code?"},
		}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	compiler := &spyCompiler{}
	ctxRec := &recordingContextRecorder{}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Compiler = compiler
		d.ContextRecorder = ctxRec
	})
	handle := h.start(t, "task-1")

	// Wake the await with an external event (buffered until the loop parks).
	sig := agent.EventSignal(shadway.ExternalEvent{
		Capability: "browser", Kind: "browser.run_update", TaskID: "task-1",
		Payload: map[string]any{"status": "completed"},
	})
	if err := scheduler.Wake(h.rt, "task-1", agent.AwaitTopic("task-1"), sig); err != nil {
		t.Fatalf("Wake (event): %v", err)
	}

	// Answer the input request via its notified resume topic, as the app would.
	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no input-request notification was sent")
	}
	if err := scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{Approved: true}); err != nil {
		t.Fatalf("Wake (input): %v", err)
	}

	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}

	triggers, states := compiler.seen()
	wantKinds := []agent.TriggerKind{agent.TriggerInitial, agent.TriggerTimer, agent.TriggerEvent, agent.TriggerInput}
	if len(triggers) != len(wantKinds) {
		t.Fatalf("compiler called %d times, want %d (%+v)", len(triggers), len(wantKinds), triggers)
	}
	for i, want := range wantKinds {
		if triggers[i].Kind != want {
			t.Errorf("wake %d trigger = %s, want %s", i, triggers[i].Kind, want)
		}
		if triggers[i].Wake != i {
			t.Errorf("wake %d trigger.Wake = %d", i, triggers[i].Wake)
		}
	}
	if triggers[2].Signal == nil || triggers[2].Signal.Data["kind"] != "browser.run_update" {
		t.Errorf("event trigger did not carry its signal: %+v", triggers[2].Signal)
	}
	if states[0].Working.Plan != "" {
		t.Error("wake 0 must see zero-value WorkingState (nothing written yet)")
	}
	for i := 1; i < len(states); i++ {
		if states[i].Working.Plan != "cancel via portal" {
			t.Errorf("wake %d state lost the model's WorkingState: %+v", i, states[i].Working)
		}
	}

	contexts := ctxRec.all()
	if len(contexts) != len(wantKinds) {
		t.Fatalf("context recorder saw %d records, want %d", len(contexts), len(wantKinds))
	}
	for i, cc := range contexts {
		if cc.TaskID != "task-1" || cc.Wake != i || cc.Trigger.Kind != wantKinds[i] {
			t.Errorf("CompiledContext %d = {task %s, wake %d, %s}, want {task-1, %d, %s}",
				i, cc.TaskID, cc.Wake, cc.Trigger.Kind, i, wantKinds[i])
		}
		if cc.Prompt.Meta["wake"] != strconv.Itoa(i) {
			t.Errorf("CompiledContext %d prompt is not the wake-%d prompt", i, i)
		}
		if !cc.At.Equal(ref) {
			t.Errorf("CompiledContext %d At = %v, want the wake's clock reading", i, cc.At)
		}
		if cc.ID != "context:6:task-1:"+strconv.Itoa(i) {
			t.Errorf("CompiledContext %d ID = %q, want deterministic context identity", i, cc.ID)
		}
	}

	// The final state persisted the model's scratchpad.
	if got := h.store.snapshot().Working.Plan; got != "cancel via portal" {
		t.Errorf("persisted Working.Plan = %q", got)
	}
}

// TestReconciledTimeoutSurfacesAndWritesFacts is Phase 4's exit criterion at
// the loop level: a send times out (indeterminate), the binding's reconciler
// confirms it actually landed, and the loop (1) records execution and
// reconciliation as separate events, (2) writes the observation's learnings
// into world state as verified facts, (3) surfaces both lines to the planner
// on the next wake, and (4) never executes the action a second time.
func TestReconciledTimeoutSurfacesAndWritesFacts(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{
			Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
			Next:    agent.Directive{Kind: agent.DirectiveContinue},
		},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "confirmed done"}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})
	h.executor.result = shadway.Result{OK: false, Err: "interaction_timeout", Indeterminate: true}
	h.executor.observation = &shadway.Observation{
		Status:   shadway.ObservationConfirmed,
		Evidence: "run-artifact/final.png",
		Output:   map[string]any{"subscription_status": "cancelled", "confirmation_code": "XK-9"},
	}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}
	if calls := h.executor.calls(); len(calls) != 1 {
		t.Fatalf("executor calls = %d, want exactly 1 — reconciliation must not re-execute", len(calls))
	}

	// Separate events, in order: executed (the timeout) then reconciled (the truth).
	events := h.recorder.all()
	if len(events) != 2 {
		t.Fatalf("recorded %d events, want executed + reconciled", len(events))
	}
	if events[0].Result == nil || !events[0].Result.Indeterminate || events[0].Observation != nil {
		t.Errorf("first event should be the indeterminate execution: %+v", events[0])
	}
	if events[1].Observation == nil || events[1].Observation.Status != shadway.ObservationConfirmed {
		t.Errorf("second event should carry the confirmation: %+v", events[1])
	}

	// The observation's output became verified facts (sorted key order).
	facts := h.store.snapshot().World.Facts
	if len(facts) != 2 {
		t.Fatalf("world facts = %+v, want the observation's two outputs", facts)
	}
	if facts[0].Key != "confirmation_code" || facts[1].Key != "subscription_status" {
		t.Errorf("fact keys = [%s, %s], want sorted [confirmation_code, subscription_status]", facts[0].Key, facts[1].Key)
	}
	for _, f := range facts {
		if f.Status != agent.FactVerified || f.Source != "run-artifact/final.png" || !f.ObservedAt.Equal(ref) {
			t.Errorf("fact %+v: want verified, evidence-sourced, clock-stamped", f)
		}
	}

	// The planner's next prompt carries both the failure and the truth.
	prompts := h.planner.seenPrompts()
	if len(prompts) != 2 {
		t.Fatalf("planner saw %d prompts, want 2", len(prompts))
	}
	var sawExec, sawRecon bool
	for _, m := range prompts[1].Messages {
		if strings.Contains(m.Content, "failed: interaction_timeout") {
			sawExec = true
		}
		if strings.Contains(m.Content, "reconciled \"browser.cancel\" -> confirmed") {
			sawRecon = true
		}
	}
	if !sawExec || !sawRecon {
		t.Errorf("next prompt missing executed/reconciled lines (exec=%v recon=%v): %+v", sawExec, sawRecon, prompts[1].Messages)
	}
}

// TestUnknownObservationWritesNothingAndSurfaces: "we still don't know" is a
// first-class answer — it reaches the planner and teaches the world state
// nothing.
func TestUnknownObservationWritesNothingAndSurfaces(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "planner decided"}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})
	h.executor.result = shadway.Result{OK: false, Err: "timeout", Indeterminate: true}
	h.executor.observation = &shadway.Observation{Status: shadway.ObservationUnknown, Evidence: "sent folder unreadable"}

	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if facts := h.store.snapshot().World.Facts; len(facts) != 0 {
		t.Errorf("unknown observation wrote facts: %+v", facts)
	}
	found := false
	for _, m := range h.planner.seenPrompts()[1].Messages {
		if strings.Contains(m.Content, "-> unknown") {
			found = true
		}
	}
	if !found {
		t.Error("the unknown judgment did not reach the planner")
	}
}

// TestWorldStateConflictNotOverwrite pins the Upsert ladder directly: verified
// over different-verified marks conflicted; verified over asserted replaces;
// same value refreshes.
func TestWorldStateConflictNotOverwrite(t *testing.T) {
	t.Parallel()
	w := &agent.WorldState{}

	w.Upsert(agent.Fact{Key: "price", Value: 390, Status: agent.FactAsserted, Source: "email"})
	w.Upsert(agent.Fact{Key: "price", Value: 410, Status: agent.FactVerified, Source: "portal"})
	if w.Facts[0].Status != agent.FactVerified || w.Facts[0].Value != 410 {
		t.Errorf("verification correcting an assertion must replace: %+v", w.Facts[0])
	}

	w.Upsert(agent.Fact{Key: "price", Value: 410, Status: agent.FactVerified, Source: "portal-2"})
	if w.Facts[0].Status != agent.FactVerified || w.Facts[0].Source != "portal-2" {
		t.Errorf("agreeing value must refresh, not conflict: %+v", w.Facts[0])
	}

	w.Upsert(agent.Fact{Key: "price", Value: 425, Status: agent.FactVerified, Source: "carrier"})
	if w.Facts[0].Status != agent.FactConflicted {
		t.Errorf("two verified sources disagreeing must mark conflicted: %+v", w.Facts[0])
	}

	w.Upsert(agent.Fact{Key: "price", Value: 430, Status: agent.FactVerified, Source: "carrier-2"})
	if w.Facts[0].Status != agent.FactConflicted {
		t.Errorf("a conflicted fact stays conflicted until Phase 8 resolution: %+v", w.Facts[0])
	}
}

// TestPreflightRejectsWholePlanOnInvalidProposal proves the all-or-nothing
// preflight: a turn with one valid and one invalid proposal executes neither,
// records the invalid one as action.rejected plus a plan_rejected note, and
// re-plans — the valid proposal never runs on the strength of its bad turn-mate.
func TestPreflightRejectsWholePlanOnInvalidProposal(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{
			Actions: []shadway.ProposedAction{{Name: "browser.cancel"}, {Name: ""}},
			Next:    agent.Directive{Kind: agent.DirectiveContinue},
		},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %q, want done", out.Status)
	}
	if got := executedNames(h.executor.calls()); len(got) != 0 {
		t.Fatalf("executed %v, want nothing (whole plan rejected)", got)
	}

	var sawRejected, sawPlanRejected bool
	for _, e := range h.recorder.all() {
		if e.Kind == agent.EventActionRejected {
			sawRejected = true
			if e.Rejection == nil || e.Rejection.Reason != string(agent.RejectUnknownTool) {
				t.Errorf("rejection = %+v, want unknown_tool", e.Rejection)
			}
		}
		if e.Kind == agent.EventLoopNote && e.Loop != nil && e.Loop.Code == "plan_rejected" {
			sawPlanRejected = true
		}
	}
	if !sawRejected || !sawPlanRejected {
		t.Errorf("recorded rejected=%v planRejected=%v, want both", sawRejected, sawPlanRejected)
	}
}

func TestInvalidPlanIsMeteredAndCannotExecute(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{InvalidResponse: true, Next: agent.Directive{Kind: agent.DirectiveDone}, Inference: &shadway.InferenceUsage{Purpose: shadway.InferencePlanner, InvalidResponse: true, OutputTokens: 42}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "valid"}, Inference: &shadway.InferenceUsage{Purpose: shadway.InferencePlanner, OutputTokens: 10}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{InferenceRetryBackoff: time.Millisecond})
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusDone || h.planner.callCount() != 2 {
		t.Fatalf("invalid plan was not discarded: outcome %+v, calls %d", out, h.planner.callCount())
	}
	var tokens int64
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventInferenceCompleted && ev.Inference != nil {
			tokens += ev.Inference.OutputTokens
		}
	}
	if tokens != 52 {
		t.Fatalf("recorded output tokens = %d, want 52", tokens)
	}
}

func TestInvalidControlResponseRetriesAreBoundedAndMetered(t *testing.T) {
	t.Parallel()
	plans := make([]agent.Plan, 20)
	for i := range plans {
		plans[i] = agent.Plan{InvalidResponse: true, Inference: &shadway.InferenceUsage{
			Purpose: shadway.InferencePlanner, InvalidResponse: true, OutputTokens: 7,
		}}
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{
		MaxInferencesPerWake: 3, InferenceRetryBackoff: time.Millisecond,
		PlanBackoff: time.Millisecond, MaxPlanFailures: 1,
	})
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusPaused || h.planner.callCount() != 3 {
		t.Fatalf("invalid responses exceeded budget: outcome %+v, calls %d", out, h.planner.callCount())
	}
	var tokens int64
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventInferenceCompleted && ev.Inference != nil {
			tokens += ev.Inference.OutputTokens
		}
	}
	if tokens != 21 {
		t.Fatalf("recorded output tokens = %d, want 21", tokens)
	}
}

func TestPolicyPauseStopsExternalOperationsBeforePlanning(t *testing.T) {
	t.Parallel()
	ops := &fakeOperations{}
	ctrl := &scriptedController{script: []agent.Control{{PauseRequested: true, StopOperations: true}}}
	h := newHarnessWith(t, cancelTask(), nil, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) { d.Controller = ctrl; d.Operations = ops })
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome=%+v", out)
	}
	if got := ops.canceledTasks(); len(got) != 1 || got[0] != "task-1" {
		t.Fatalf("cancelled tasks=%v", got)
	}
}

// TestPendingWakeStartsOnTheEvent proves a reopened task's first wake is an
// event wake carrying the signal that reopened it, and that the signal is
// consumed: it is recorded once and never re-fires on a later wake.
func TestPendingWakeStartsOnTheEvent(t *testing.T) {
	plans := []agent.Plan{
		{Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "answered"}},
	}
	compiler := &spyCompiler{}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Compiler = compiler
	})
	sig := agent.EventSignal(shadway.ExternalEvent{
		Capability: "sms", Kind: "sms.received", TaskID: "task-1",
		Payload: map[string]any{"message_id": "msg_1", "body": "Is Tuesday ok?"},
	})
	h.store.state = agent.State{Status: agent.StatusDone, PendingWake: &sig}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v, want done", out)
	}
	triggers, _ := compiler.seen()
	if len(triggers) != 2 {
		t.Fatalf("compiler called %d times, want 2", len(triggers))
	}
	if triggers[0].Kind != agent.TriggerEvent || triggers[0].Signal == nil || triggers[0].Signal.Data["kind"] != "sms.received" {
		t.Errorf("first wake = %+v, want an event wake on the reopening text", triggers[0])
	}
	if triggers[1].Kind == agent.TriggerEvent {
		t.Errorf("second wake re-fired the pending event: %+v", triggers[1])
	}
	if h.store.snapshot().PendingWake != nil {
		t.Error("pending wake was not cleared")
	}
	notes := 0
	for _, e := range h.recorder.all() {
		if e.Loop != nil && e.Loop.Code == "await_signal" {
			notes++
		}
	}
	if notes != 1 {
		t.Errorf("recorded %d await_signal notes, want 1", notes)
	}
}
