//go:build eval

package longrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	_ "github.com/dbos-inc/dbos-transact-golang/dbos/driver/sqlite"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/scheduler"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/planner"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter"
)

const (
	defaultModel = "openrouter/deepseek/deepseek-v4.1-flash"
	maxWakes     = 80
	trialTimeout = 40 * time.Minute
	// realPark is how long the loop really blocks on a sleep or an await; the
	// pump jumps virtual time well before it elapses.
	realPark = 2 * time.Second
	quiet    = 250 * time.Millisecond
)

// arm is one configuration under test: which compiler assembles the prompt and
// how the working-set guards behave.
type arm struct {
	compiler string
	guards   agent.GuardMode
}

func (a arm) String() string {
	g := string(a.guards)
	if g == "" {
		g = "off"
	}
	return a.compiler + "+" + g
}

// report is one trial's account, graded from the world, not from what the
// model said.
type report struct {
	Scenario       string          `json:"scenario"`
	Arm            string          `json:"arm"`
	Model          string          `json:"model"`
	Status         string          `json:"status"`
	Error          string          `json:"error,omitempty"`
	GoalMet        bool            `json:"goal_met"`
	PrematureDone  bool            `json:"premature_done"`
	Checks         map[string]bool `json:"checks"`
	ModelCalls     int             `json:"model_calls"`
	Actions        int             `json:"actions"`
	FailedActions  int             `json:"failed_actions"`
	DeadRepeats    int             `json:"dead_repeats"`
	Redos          int             `json:"redos"`
	HumanAsks      int             `json:"human_asks"`
	InputTokens    int64           `json:"input_tokens"`
	CachedTokens   int64           `json:"cached_tokens"`
	OutputTokens   int64           `json:"output_tokens"`
	ReasonTokens   int64           `json:"reasoning_tokens"`
	UpdateBytes    int             `json:"update_plan_bytes"`
	Updates        int             `json:"update_plan_calls"`
	CostUSD        float64         `json:"cost_usd"`
	ModelSeconds   float64         `json:"model_seconds"`
	RoutineCalls   int             `json:"routine_calls"`
	MaxPromptBytes int             `json:"max_prompt_bytes"`
	SystemChanges  int             `json:"system_prompt_changes"`
	GuardNotes     map[string]int  `json:"loop_notes,omitempty"`
	VirtualDays    float64         `json:"virtual_days"`
	WallSeconds    float64         `json:"wall_seconds"`
	Transcript     []string        `json:"transcript"`
}

// TestLongRun drives each scenario once per arm against a real planner model.
func TestLongRun(t *testing.T) {
	key := os.Getenv("SHADWAYD_OPENROUTER_API_KEY")
	if key == "" {
		t.Skip("SHADWAYD_OPENROUTER_API_KEY is not set")
	}
	model := envOr("EVAL_MODEL", defaultModel)
	registry := buildRegistry(t, key, model, os.Getenv("EVAL_ROUTINE_MODEL"))
	arms := parseArms(t, envOr("EVAL_ARMS", "transcript:off,working_set:enforce"))
	runs, _ := strconv.Atoi(envOr("EVAL_RUNS", "1"))
	filter := os.Getenv("EVAL_SCENARIOS")

	var (
		mu      sync.Mutex
		reports []report
	)
	t.Cleanup(func() { summarize(t, reports) })
	for _, mk := range allScenarios() {
		name := mk().name
		if filter != "" && !strings.Contains(","+filter+",", ","+name+",") {
			continue
		}
		for _, a := range arms {
			for run := range runs {
				t.Run(fmt.Sprintf("%s/%s/%d", name, a, run), func(t *testing.T) {
					t.Parallel()
					rep := runTrial(t, registry, model, mk(), a, run)
					mu.Lock()
					reports = append(reports, rep)
					mu.Unlock()
				})
			}
		}
	}
}

func runTrial(t *testing.T, registry *modeldriver.Registry, model string, sc *scenario, a arm, run int) report {
	t.Helper()
	began := time.Now()
	w := newWorld(sc, sc.start)
	taskID := fmt.Sprintf("eval-%s-%s-%d-%d", sc.name, strings.ReplaceAll(a.String(), "+", "-"), run, time.Now().UnixNano())
	store := &memStore{task: agent.Task{
		ID: taskID, Family: sc.family, Goal: sc.goal, Grants: grants(sc.caps),
		Mandate: shadway.Mandate{
			Version: 1, ExpiresAt: sc.start.Add(60 * 24 * time.Hour), Capabilities: sc.caps,
			Allow: []shadway.Rule{{ID: "all"}}, Limits: shadway.Limits{MaxActions: 200},
		},
	}}
	rec := &recorder{}
	meter := &meter{}

	pl, err := planner.New(registry, toolSource{model: model, tools: sc.tools}, planner.Config{
		ReasoningEffort:        os.Getenv("EVAL_REASONING_EFFORT"),
		RoutineReasoningEffort: os.Getenv("EVAL_ROUTINE_EFFORT"),
		RoutineModel:           os.Getenv("EVAL_ROUTINE_MODEL"),
	})
	if err != nil {
		t.Fatalf("planner: %v", err)
	}
	compiler, err := runtimeadapt.NewCompilerNamed(a.compiler)
	if err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agent.Deps{
		Planner:             &warpPlanner{inner: pl, w: w, m: meter},
		Store:               store,
		Executor:            w,
		Recorder:            rec,
		Notifier:            notifier{w: w},
		Clock:               w.clock,
		Compiler:            compiler,
		ActionCompiler:      toolCompiler{tools: sc.tools},
		ContinuationDeriver: runtimeadapt.NewContinuationDeriver(),
		Asker:               asker{w: w},
	}, agent.Config{
		MaxWakes: maxWakes, GuardMode: a.guards, ApprovalTimeout: 30 * time.Second,
		PlanBackoff: 200 * time.Millisecond, InferenceRetryBackoff: 2 * time.Second, AdmissionWaitFloor: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := scheduler.New(context.Background(), scheduler.Config{
		AppName: "longrun-eval", AppVersion: "eval",
		SystemDatabaseURL: "sqlite:" + filepath.Join(t.TempDir(), "dbos.sqlite"),
	})
	if err != nil {
		t.Fatal(err)
	}
	dbos.RegisterWorkflow(rt.DBOS(), ag.Run)
	if err := rt.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Stop() }()

	w.deliver = func(ev shadway.ExternalEvent) error {
		return scheduler.Wake(rt, taskID, agent.AwaitTopic(taskID), agent.EventSignal(ev), "wake:"+ev.ProviderEventID)
	}
	w.answer = func(topic string, sig agent.Signal) error { return scheduler.Wake(rt, taskID, topic, sig) }

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := w.step(quiet); err != nil {
					t.Errorf("pump: %v", err)
					return
				}
			}
		}
	}()
	defer func() { cancel(); wg.Wait() }()

	handle, err := dbos.RunWorkflow(rt.DBOS(), ag.Run, taskID, dbos.WithWorkflowID(taskID))
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		out agent.Outcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := handle.GetResult()
		done <- result{out, err}
	}()
	var res result
	select {
	case res = <-done:
	case <-time.After(trialTimeout):
		_ = dbos.CancelWorkflow(rt.DBOS(), taskID)
		res = <-done
		res.err = fmt.Errorf("trial timed out after %s: %v", trialTimeout, res.err)
	}

	g := sc.grade(w)
	rep := report{
		Scenario: sc.name, Arm: a.String(), Model: model, Status: string(res.out.Status),
		GoalMet: g.met, Checks: g.checks, WallSeconds: time.Since(began).Seconds(),
		VirtualDays: w.clock.Now().Sub(sc.start).Hours() / 24, GuardNotes: map[string]int{},
	}
	if res.err != nil {
		rep.Error = res.err.Error()
	}
	rep.PrematureDone = res.out.Status == agent.StatusDone && !g.met
	for _, act := range w.snapshotActions() {
		rep.Actions++
		if !act.OK {
			rep.FailedActions++
		}
		if act.Repeat {
			rep.DeadRepeats++
		}
		if act.Redo {
			rep.Redos++
		}
		line := fmt.Sprintf("%s %s %s → ok=%v", act.At.Format("Jan 02 15:04"), act.Name, compactParams(act.Params), act.OK)
		if act.Err != "" {
			line += " err=" + act.Err
		}
		rep.Transcript = append(rep.Transcript, line)
	}
	rep.HumanAsks = len(w.asks)
	meter.fill(&rep)
	for _, ev := range rec.all() {
		// Every loop note, not only the guards': a run that pauses must say why.
		if ev.Kind == agent.EventLoopNote && ev.Loop != nil {
			rep.GuardNotes[ev.Loop.Code]++
		}
		if ev.Kind == agent.EventActionRejected && ev.Rejection != nil && ev.Rejection.Reason == string(agent.RejectRepeatBlocked) {
			rep.GuardNotes["repeat_blocked"]++
		}
	}
	writeReport(t, rep, store.snapshot())
	t.Logf("%s %s: status=%s goal=%v premature=%v calls=%d actions=%d dead_repeats=%d redos=%d cached=%.0f%% cost=$%.4f checks=%v",
		sc.name, a, rep.Status, rep.GoalMet, rep.PrematureDone, rep.ModelCalls, rep.Actions, rep.DeadRepeats, rep.Redos,
		pct(rep.CachedTokens, rep.InputTokens), rep.CostUSD, rep.Checks)
	return rep
}

// warpPlanner is the planner the loop sees. It measures each call and turns a
// long sleep or wait into a short real one plus a virtual-time jump, so a
// three-week task runs in minutes. The loop, the gateway, and the directives
// are otherwise untouched.
type warpPlanner struct {
	inner agent.Planner
	w     *world
	m     *meter
}

func (p *warpPlanner) Plan(ctx context.Context, prompt shadway.Prompt) (agent.Plan, error) {
	p.w.clock.advance(time.Minute)
	p.m.prompt(prompt)
	plan, err := p.inner.Plan(ctx, prompt)
	if err != nil {
		return plan, err
	}
	p.m.plan(plan)
	now := p.w.clock.Now()
	switch plan.Next.Kind {
	case agent.DirectiveSleep:
		p.w.requestPark(park{until: now.Add(plan.Next.After)})
		plan.Next.After = realPark
	case agent.DirectiveAwait:
		timeout := plan.Next.Timeout
		if timeout <= 0 {
			timeout = 72 * time.Hour
		}
		p.w.requestPark(park{until: now.Add(timeout), await: true})
		plan.Next.Timeout = realPark
	default:
		p.w.touchActivity()
	}
	return plan, nil
}

// meter accumulates model-call usage and prompt shape.
type meter struct {
	mu            sync.Mutex
	calls         int
	in, out, hit  int64
	reason        int64
	updateBytes   int
	updates       int
	costNano      int64
	modelMillis   int64
	routine       int
	maxBytes      int
	lastSystem    string
	systemChanges int
}

func (m *meter) prompt(p shadway.Prompt) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(p.System)
	for _, msg := range p.Messages {
		n += len(msg.Content)
	}
	m.maxBytes = max(m.maxBytes, n)
	if m.calls > 0 && p.System != m.lastSystem {
		m.systemChanges++
	}
	m.lastSystem = p.System
	m.calls++
	if p.Meta[agent.MetaTurn] == agent.TurnRoutine {
		m.routine++
	}
}

func (m *meter) plan(pl agent.Plan) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pl.Update != nil {
		raw, _ := json.Marshal(pl.Update)
		m.updateBytes += len(raw)
		m.updates++
	}
	u := pl.Inference
	if u == nil {
		return
	}
	if u.ReasoningTokens != nil {
		m.reason += *u.ReasoningTokens
	}
	m.in += u.InputTokens
	m.out += u.OutputTokens
	if u.CachedTokens != nil {
		m.hit += *u.CachedTokens
	}
	if u.CostNanoUSD != nil {
		m.costNano += *u.CostNanoUSD
	}
	m.modelMillis += u.LatencyMillis
}

func (m *meter) fill(r *report) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.ModelCalls, r.InputTokens, r.OutputTokens, r.CachedTokens = m.calls, m.in, m.out, m.hit
	r.ReasonTokens, r.UpdateBytes, r.Updates = m.reason, m.updateBytes, m.updates
	r.CostUSD = float64(m.costNano) / 1e9
	r.MaxPromptBytes, r.SystemChanges = m.maxBytes, m.systemChanges
	r.ModelSeconds, r.RoutineCalls = float64(m.modelMillis)/1000, m.routine
}

// toolCompiler is the eval's ProposalCompiler: it validates a proposal against
// the scenario's tool list, as the production ActionResolver validates against
// pinned schemas, and attaches the runtime-owned metadata a spec carries.
type toolCompiler struct{ tools []evalTool }

func (c toolCompiler) Compile(_ context.Context, _ agent.Task, _ agent.State, p shadway.ProposedAction) (shadway.Action, error) {
	var tool *evalTool
	for i := range c.tools {
		if c.tools[i].name == p.Name {
			tool = &c.tools[i]
		}
	}
	if tool == nil {
		return shadway.Action{}, &agent.ProposalError{Proposal: p, Reason: agent.RejectUnknownTool}
	}
	var bad []string
	for _, req := range tool.required {
		if _, ok := p.Params[req]; !ok {
			bad = append(bad, req)
		}
	}
	for k := range p.Params {
		if _, ok := tool.params[k]; !ok {
			bad = append(bad, k)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return shadway.Action{}, &agent.ProposalError{Proposal: p, Reason: agent.RejectSchemaMismatch, Fields: bad}
	}
	effect := shadway.EffectWrite
	if tool.read {
		effect = shadway.EffectRead
	}
	action := shadway.Action{Name: p.Name, Params: p.Params, Effect: effect, RepeatIdentity: tool.identity}
	if to := firstAddr(p.Params["to"]); to != "" {
		action.Audience = []string{to}
	}
	return action, nil
}

type toolSource struct {
	model string
	tools []evalTool
}

func (s toolSource) ToolsFor(context.Context, shadway.Prompt) (string, []modeldriver.Tool, error) {
	out := make([]modeldriver.Tool, 0, len(s.tools))
	for _, tool := range s.tools {
		props := map[string]any{}
		for name, typ := range tool.params {
			switch typ {
			case "array":
				props[name] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
			default:
				props[name] = map[string]any{"type": typ}
			}
		}
		schema := map[string]any{"type": "object", "properties": props}
		if len(tool.required) > 0 {
			schema["required"] = tool.required
		}
		raw, err := json.Marshal(schema)
		if err != nil {
			return "", nil, err
		}
		out = append(out, modeldriver.Tool{Name: tool.name, Description: tool.desc, InputSchema: raw})
	}
	return s.model, out, nil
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

type recorder struct {
	mu     sync.Mutex
	events []agent.Event
	seen   map[string]bool
}

func (r *recorder) Record(_ context.Context, _ string, e agent.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	if r.seen[e.ID] {
		return nil
	}
	r.seen[e.ID] = true
	r.events = append(r.events, e)
	return nil
}

func (r *recorder) all() []agent.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]agent.Event(nil), r.events...)
}

// asker puts a job's questions to the scenario's scripted person, as the
// production Asker puts them to the workspace's people. The answer arrives
// half an hour of virtual time later as the same decision wake production
// sends (service.DecisionWake), so a job that asks keeps working and is
// graded on the outcome. Without it the loop refused every question, and a
// model that asked before changing a record was scored as failing.
type asker struct{ w *world }

func (a asker) Ask(_ context.Context, req agent.AskRequest) (string, error) {
	w := a.w
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seq++
	id := "dec_" + strconv.Itoa(w.seq)
	question := strings.TrimSpace(req.Ask.Headline + "\n" + req.Ask.Why)
	w.asks = append(w.asks, question)
	w.pending = append(w.pending, timedEvent{at: w.clock.Now().Add(30 * time.Minute), ev: shadway.ExternalEvent{
		Provider: "decision", ProviderEventID: id, Capability: "decision", Kind: agent.DecisionAnswered,
		CorrelationKey: "decision:" + id,
		Payload: map[string]any{
			"decision": id, "question": req.Ask.Headline,
			"text": w.sc.human(w, question), "channel": "eval",
		},
	}})
	return id, nil
}

type notifier struct{ w *world }

func (n notifier) Notify(_ context.Context, note shadway.Notification) error {
	n.w.queueAnswer(note)
	return nil
}

func buildRegistry(t *testing.T, key string, models ...string) *modeldriver.Registry {
	t.Helper()
	features := make(map[string][]modeldriver.Feature, len(models))
	for _, m := range models {
		if m != "" {
			features[strings.TrimPrefix(m, "openrouter/")] = []modeldriver.Feature{modeldriver.FeatureTools}
		}
	}
	order, err := openrouter.ParseProviderOrder(envOr("SHADWAYD_OPENROUTER_PROVIDER_ORDER", openrouter.DefaultProviderOrder))
	if err != nil {
		t.Fatal(err)
	}
	d, err := openrouter.New(key,
		openrouter.WithModelFeatures(features),
		openrouter.WithProviderOrder(order))
	if err != nil {
		t.Fatal(err)
	}
	reg := modeldriver.NewRegistry()
	reg.Register("openrouter", d)
	return reg
}

func parseArms(t *testing.T, spec string) []arm {
	t.Helper()
	var out []arm
	for _, part := range strings.Split(spec, ",") {
		compiler, guards, _ := strings.Cut(strings.TrimSpace(part), ":")
		a := arm{compiler: compiler}
		switch guards {
		case "", "off":
		case "warn":
			a.guards = agent.GuardWarn
		case "enforce":
			a.guards = agent.GuardEnforce
		default:
			t.Fatalf("EVAL_ARMS: unknown guard mode %q", guards)
		}
		out = append(out, a)
	}
	return out
}

func grants(caps []string) []shadway.Grant {
	out := make([]shadway.Grant, 0, len(caps))
	for _, c := range caps {
		out = append(out, shadway.Grant{Capability: c, CredentialRef: "eval"})
	}
	return out
}

func writeReport(t *testing.T, rep report, st agent.State) {
	t.Helper()
	dir := os.Getenv("EVAL_OUT")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Errorf("EVAL_OUT: %v", err)
		return
	}
	base := filepath.Join(dir, fmt.Sprintf("%s-%s", rep.Scenario, strings.ReplaceAll(rep.Arm, "+", "-")))
	raw, _ := json.MarshalIndent(rep, "", "  ")
	_ = os.WriteFile(base+".json", raw, 0o644)
	stRaw, _ := json.MarshalIndent(struct {
		Plan        agent.WorkPlan     `json:"plan"`
		Attempts    []agent.Attempt    `json:"attempts"`
		Commitments []agent.Commitment `json:"commitments"`
		Progress    agent.Progress     `json:"progress"`
	}{st.Plan, st.Attempts, st.Commitments, st.Progress}, "", "  ")
	_ = os.WriteFile(base+".state.json", stRaw, 0o644)
}

func summarize(t *testing.T, reps []report) {
	if len(reps) == 0 {
		return
	}
	sort.Slice(reps, func(i, j int) bool {
		if reps[i].Scenario != reps[j].Scenario {
			return reps[i].Scenario < reps[j].Scenario
		}
		return reps[i].Arm < reps[j].Arm
	})
	var b strings.Builder
	b.WriteString("\nscenario     arm                     status   goal  premature  calls  routine  model_s  dead_rep  redo  asks  cached  cost\n")
	for _, r := range reps {
		fmt.Fprintf(&b, "%-12s %-23s %-8s %-5v %-10v %-6d %-8d %-8.1f %-9d %-5d %-5d %5.0f%%  $%.4f\n",
			r.Scenario, r.Arm, r.Status, r.GoalMet, r.PrematureDone, r.ModelCalls, r.RoutineCalls, r.ModelSeconds,
			r.DeadRepeats, r.Redos, r.HumanAsks, pct(r.CachedTokens, r.InputTokens), r.CostUSD)
	}
	t.Log(b.String())
}

func pct(a, b int64) float64 {
	if b == 0 {
		return 0
	}
	return 100 * float64(a) / float64(b)
}

func compactParams(p map[string]any) string {
	raw, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	s := string(raw)
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
