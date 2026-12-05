package recipebind

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// halt is why a walk stopped before its path ended. park means the walk is
// waiting (the operation is already parked or deferred) and will resume on a
// later drive; stop means the firing was canceled; otherwise the walk failed
// with code.
type halt struct {
	park    bool
	stop    bool
	code    recipe.Code
	message string
	// err is an infrastructure failure (a lost lease, a database error). It
	// is not the firing's failure: the driver returns it and the operation is
	// retried by whoever holds the lease next.
	err error
}

func failf(code recipe.Code, format string, args ...any) *halt {
	return &halt{code: code, message: fmt.Sprintf(format, args...)}
}

func parked() *halt { return &halt{park: true} }

// stepDoc is what one journaled step records: the step's output for later
// formulas, and whatever the walk needs to replay the step exactly (the
// branch an If took, the items a For-each walked, when a Wait ends, the
// request a write sent).
type stepDoc struct {
	Output  map[string]any  `json:"output,omitempty"`
	Branch  recipe.Port     `json:"branch,omitempty"`
	Items   []any           `json:"items,omitempty"`
	Until   *time.Time      `json:"until,omitempty"`
	Request *recipe.Request `json:"request,omitempty"`
	Message string          `json:"message,omitempty"`
	// Applied reports a write that landed, for compensation on a later
	// failure.
	Applied bool `json:"applied,omitempty"`
}

// ledger holds a walk's journal: what earlier drives recorded, and what this
// drive has computed but not yet written.
type ledger interface {
	recorded(seq int) (storage.RecipeStep, bool)
	record(st storage.RecipeStep)
	// take removes and returns the buffered steps, for a write that journals
	// them in its own transaction.
	take() []storage.RecipeStep
	flush(ctx context.Context) error
	buffered() int
}

// sideIO is everything a walk does outside the process: reads and writes
// through connectors, waits, questions, and child jobs. The live
// implementation acts on the operation; the dry run simulates writes.
type sideIO interface {
	now() time.Time
	// checkRunnable reports a halt when the firing may no longer act.
	checkRunnable(ctx context.Context) *halt
	read(ctx context.Context, n recipe.Node, req recipe.Request) (recipe.Response, *halt)
	write(ctx context.Context, c writeCall) (stepDoc, *halt)
	verify(ctx context.Context, n recipe.Node, target recipe.Node, targetDoc stepDoc) (recipe.Observation, *halt)
	wait(ctx context.Context, seq int, n recipe.Node, until time.Time) *halt
	child(ctx context.Context, seq int, n recipe.Node, req ChildRequest) (map[string]any, *halt)
	// useAction runs another published action as a child firing and returns
	// what it returned, parking until it finishes.
	useAction(ctx context.Context, seq int, n recipe.Node, inputs map[string]any) (map[string]any, *halt)
}

// writeCall is one write step ready to go: its evaluated request, the money
// it moves, and the business key that makes it the same write across
// firings, when the step declares one.
type writeCall struct {
	seq         int
	scope       string
	node        recipe.Node
	req         recipe.Request
	amountMinor int64
	repeatKey   string
	compensates string
}

// Limits a firing runs under. Zero fields select the defaults.
type Limits struct {
	// MaxWrites caps the writes (effects) one firing may take, a runaway
	// guard independent of any spend limit.
	MaxWrites int
	// MaxSteps caps the steps one firing may take, bounding loops over large
	// lists.
	MaxSteps int
	// FlushEvery bounds how many steps are held in memory before journaling.
	FlushEvery int
	// MaxWriteAttempts caps how many times one write is attempted when the
	// target was unavailable or a verified outcome showed it did not land.
	MaxWriteAttempts int
}

const (
	defaultMaxWrites        = 50
	defaultMaxSteps         = 5000
	defaultFlushEvery       = 64
	defaultMaxWriteAttempts = 3
)

func (l Limits) withDefaults() Limits {
	if l.MaxWrites <= 0 {
		l.MaxWrites = defaultMaxWrites
	}
	if l.MaxSteps <= 0 {
		l.MaxSteps = defaultMaxSteps
	}
	if l.FlushEvery <= 0 {
		l.FlushEvery = defaultFlushEvery
	}
	if l.MaxWriteAttempts <= 0 {
		l.MaxWriteAttempts = defaultMaxWriteAttempts
	}
	return l
}

// engine walks one firing's graph. It is built fresh for every drive; its
// only memory across drives is the ledger.
type engine struct {
	kind    recipe.Kind
	graph   recipe.Graph
	nodes   map[string]recipe.Node
	capName string
	inputs  map[string]any
	vals    *valueScope
	led     ledger
	io      sideIO
	limits  Limits

	seq      int
	writes   int
	outputs  map[string]any
	verified map[string]map[string]any
	applied  []appliedWrite
	// launch describes the firing to child jobs.
	launch ChildRequest
}

// appliedWrite is a write that landed, kept for compensation.
type appliedWrite struct {
	node string
	doc  stepDoc
}

func newEngine(kind recipe.Kind, g recipe.Graph, capName string, inputs map[string]any, led ledger, io sideIO, limits Limits) *engine {
	nodes := make(map[string]recipe.Node, len(g.Nodes))
	for _, n := range g.Nodes {
		nodes[n.ID] = n
	}
	if inputs == nil {
		inputs = map[string]any{}
	}
	return &engine{
		kind: kind, graph: g, nodes: nodes, capName: capName, inputs: inputs,
		vals: newValueScope(), led: led, io: io, limits: limits.withDefaults(),
		outputs: map[string]any{}, verified: map[string]map[string]any{},
	}
}

// run walks the graph from its entry. A nil halt means the firing finished.
// A failure after writes that declared an Undo runs those compensations,
// newest first, before returning the failure.
func (e *engine) run(ctx context.Context) *halt {
	entry, ok := e.graph.Entry()
	if !ok {
		return failf(recipe.CodeBadInput, "The recipe has no starting step.")
	}
	h := e.walk(ctx, entry.ID, nil)
	if h == nil || h.park || h.stop || h.err != nil {
		return h
	}
	if ch := e.compensate(ctx); ch != nil && (ch.park || ch.stop || ch.err != nil) {
		return ch
	}
	return h
}

// walk follows one path from start until it ends, parks, or fails. Only one
// branch of an If runs, and a loop body runs as its own path per item, so a
// firing's steps form one deterministic sequence.
func (e *engine) walk(ctx context.Context, start string, frame *loopFrame) *halt {
	for id := start; id != ""; {
		n, ok := e.nodes[id]
		if !ok {
			return failf(recipe.CodeBadInput, "The recipe points at a missing step %q.", id)
		}
		port, h := e.visit(ctx, n, frame)
		if h != nil {
			return h
		}
		if port == "" {
			return nil
		}
		next, ok := e.graph.Next(n.ID, port)
		if !ok {
			return nil
		}
		id = next
	}
	return nil
}

// visit runs or replays one step and returns the exit to follow.
func (e *engine) visit(ctx context.Context, n recipe.Node, frame *loopFrame) (recipe.Port, *halt) {
	e.seq++
	if e.seq > e.limits.MaxSteps {
		return "", failf(recipe.CodeRejected, "The firing took more than %d steps, so it was stopped.", e.limits.MaxSteps)
	}
	seq := e.seq
	if st, ok := e.led.recorded(seq); ok {
		if st.NodeID != n.ID {
			return "", failf(recipe.CodeUnavailable, "The firing's record does not match its recipe at step %d.", seq)
		}
		return e.replay(ctx, n, st, frame)
	}
	if e.led.buffered() >= e.limits.FlushEvery {
		if err := e.led.flush(ctx); err != nil {
			return "", ioHalt(err)
		}
	}
	return e.execute(ctx, n, seq, frame)
}

// replay re-applies a journaled step without repeating it.
func (e *engine) replay(ctx context.Context, n recipe.Node, st storage.RecipeStep, frame *loopFrame) (recipe.Port, *halt) {
	var doc stepDoc
	if len(st.Output) > 0 {
		if err := json.Unmarshal(st.Output, &doc); err != nil {
			return "", failf(recipe.CodeUnavailable, "The firing's record of step %q could not be read.", n.ID)
		}
	}
	e.vals.set(n.ID, doc.Output)
	if st.ErrorCode != "" {
		return "", &halt{code: recipe.Code(st.ErrorCode), message: doc.Message}
	}
	switch n.Type {
	case recipe.NodeIf:
		return doc.Branch, nil
	case recipe.NodeForEach:
		return e.loop(ctx, n, doc.Items, frame)
	case recipe.NodeWait:
		if doc.Until != nil {
			if h := e.io.wait(ctx, st.Seq, n, *doc.Until); h != nil {
				return "", h
			}
		}
	case recipe.NodeOutput:
		for k, v := range doc.Output {
			e.outputs[k] = v
		}
		return "", nil
	case recipe.NodeVerify:
		e.verified[n.ID] = doc.Output
	}
	if n.IsWrite() {
		e.writes++
		if doc.Applied {
			e.applied = append(e.applied, appliedWrite{node: n.ID, doc: doc})
		}
	}
	return recipe.PortNext, nil
}

// execute runs a step live and journals it.
func (e *engine) execute(ctx context.Context, n recipe.Node, seq int, frame *loopFrame) (recipe.Port, *halt) {
	env := e.vals.with(frame)
	scope := frame.scope()
	switch n.Type {
	case recipe.NodeTrigger, recipe.NodeInputs:
		out := make(map[string]any, len(e.inputs))
		for k, v := range e.inputs {
			out[k] = v
		}
		if h := e.preconditions(n, out); h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: out}, "")
		return recipe.PortNext, nil

	case recipe.NodeMap:
		out, h := e.evalMap(n.Values, env)
		if h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: out}, "")
		return recipe.PortNext, nil

	case recipe.NodeIf:
		ok, h := e.evalBool(n.Condition, env)
		if h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		branch := recipe.PortElse
		if ok {
			branch = recipe.PortThen
		}
		e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: map[string]any{"result": ok}, Branch: branch}, "")
		return branch, nil

	case recipe.NodeCheck:
		ok, h := e.evalBool(n.Condition, env)
		if h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		if !ok {
			return "", e.fail(seq, n, scope, failf(recipe.CodeRejected, "%s", n.Message))
		}
		e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: map[string]any{"passed": true}}, "")
		return recipe.PortNext, nil

	case recipe.NodeOutput:
		out, h := e.evalMap(n.Values, env)
		if h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		for k, v := range out {
			e.outputs[k] = v
		}
		e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: out}, "")
		return "", nil

	case recipe.NodeForEach:
		items, h := e.evalItems(n, env)
		if h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: map[string]any{"count": float64(len(items))}, Items: items}, "")
		return e.loop(ctx, n, items, frame)

	case recipe.NodeLookUp:
		return e.lookUp(ctx, n, seq, scope, env)

	case recipe.NodeCallAPI:
		if n.IsWrite() {
			return e.write(ctx, n, seq, scope, env)
		}
		return e.callRead(ctx, n, seq, scope, env)

	case recipe.NodeCreate, recipe.NodeUpdate, recipe.NodeDelete:
		return e.write(ctx, n, seq, scope, env)

	case recipe.NodeUseWebsite:
		return e.childStep(ctx, n, seq, scope, env)

	case recipe.NodeUseAction:
		inputs, h := e.evalMap(n.Values, env)
		if h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		out, h := e.io.useAction(ctx, seq, n, inputs)
		if h != nil {
			return "", e.maybeFail(seq, n, scope, h)
		}
		e.record(seq, n, scope, storage.RecipeStepChild, stepDoc{Output: out}, "")
		return recipe.PortNext, nil

	case recipe.NodeVerify:
		return e.verify(ctx, n, seq, scope)

	case recipe.NodeWait:
		until, h := e.waitUntil(n, env)
		if h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		e.record(seq, n, scope, storage.RecipeStepWait, stepDoc{Until: &until}, "")
		if h := e.io.wait(ctx, seq, n, until); h != nil {
			return "", h
		}
		return recipe.PortNext, nil

	default:
		return "", e.fail(seq, n, scope, failf(recipe.CodeBadInput, "Step %q cannot run on the main path.", n.ID))
	}
}

// loop runs a For-each body once per item and then leaves by "done".
func (e *engine) loop(ctx context.Context, n recipe.Node, items []any, frame *loopFrame) (recipe.Port, *halt) {
	body, ok := e.graph.Next(n.ID, recipe.PortEach)
	if ok {
		for i, item := range items {
			fr := &loopFrame{parent: frame, node: n.ID, item: item, index: i, count: len(items)}
			if h := e.walk(ctx, body, fr); h != nil {
				return "", h
			}
		}
	}
	e.vals.set(n.ID, map[string]any{"count": float64(len(items))})
	return recipe.PortDone, nil
}

// lookUp reads records through the connector.
func (e *engine) lookUp(ctx context.Context, n recipe.Node, seq int, scope string, env *valueScope) (recipe.Port, *halt) {
	params, h := e.params(n, env)
	if h != nil {
		return "", e.fail(seq, n, scope, h)
	}
	req := recipe.Request{Object: n.Connector.Object, Operation: recipe.OpLookup, Params: params}
	resp, h := e.io.read(ctx, n, req)
	if h != nil {
		return "", e.maybeFail(seq, n, scope, h)
	}
	records, _ := resp.Output["records"].([]any)
	out := map[string]any{"records": records, "count": float64(len(records)), "found": len(records) > 0}
	if len(records) > 0 {
		if first, ok := records[0].(map[string]any); ok {
			for k, v := range first {
				if _, taken := out[k]; !taken {
					out[k] = v
				}
			}
		}
	}
	if out["records"] == nil {
		out["records"] = []any{}
	}
	e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: out}, "")
	return recipe.PortNext, nil
}

// callRead makes a read-only raw call.
func (e *engine) callRead(ctx context.Context, n recipe.Node, seq int, scope string, env *valueScope) (recipe.Port, *halt) {
	params, h := e.params(n, env)
	if h != nil {
		return "", e.fail(seq, n, scope, h)
	}
	params["operation"] = n.Connector.Operation
	req := recipe.Request{Object: n.Connector.Object, Operation: recipe.OpCall, Params: params}
	resp, h := e.io.read(ctx, n, req)
	if h != nil {
		return "", e.maybeFail(seq, n, scope, h)
	}
	out := copyMap(resp.Output)
	e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: out}, "")
	return recipe.PortNext, nil
}

// write performs one write step as its own judged, fenced effect.
func (e *engine) write(ctx context.Context, n recipe.Node, seq int, scope string, env *valueScope) (recipe.Port, *halt) {
	if e.writes >= e.limits.MaxWrites {
		return "", e.fail(seq, n, scope, failf(recipe.CodeRejected,
			"The firing tried more than %d writes, so it was stopped before step %q.", e.limits.MaxWrites, n.ID))
	}
	req, amount, h := e.writeRequest(n, env)
	if h != nil {
		return "", e.fail(seq, n, scope, h)
	}
	key, h := e.repeatKey(n, env)
	if h != nil {
		return "", e.fail(seq, n, scope, h)
	}
	doc, h := e.io.write(ctx, writeCall{seq: seq, scope: scope, node: n, req: req, amountMinor: amount, repeatKey: key})
	if h != nil {
		return "", e.maybeFail(seq, n, scope, h)
	}
	e.writes++
	e.vals.set(n.ID, doc.Output)
	if doc.Applied {
		e.applied = append(e.applied, appliedWrite{node: n.ID, doc: doc})
	}
	return recipe.PortNext, nil
}

// writeRequest evaluates a write step into the connector request.
func (e *engine) writeRequest(n recipe.Node, env *valueScope) (recipe.Request, int64, *halt) {
	var req recipe.Request
	if n.Type == recipe.NodeUseWebsite {
		return req, 0, failf(recipe.CodeBadInput, "A website step runs as a child job, not a direct write.")
	}
	params, h := e.params(n, env)
	if h != nil {
		return req, 0, h
	}
	req = recipe.Request{Object: n.Connector.Object, Operation: string(n.Type), Params: params}
	if n.Type == recipe.NodeCallAPI {
		params["operation"] = n.Connector.Operation
		req.Operation = recipe.OpCall
	}
	var amount int64
	if n.Write != nil && n.Write.Amount != "" {
		v, h := e.eval(n.Write.Amount, env)
		if h != nil {
			return req, 0, h
		}
		f, ok := v.(float64)
		if !ok || f < 0 || f != float64(int64(f)) {
			return req, 0, failf(recipe.CodeBadInput, "The amount for step %q must be a whole, non-negative number of minor units.", n.ID)
		}
		amount = int64(f)
	}
	return req, amount, nil
}

// verify reads back the write a Verify step checks and compares it with the
// step's expectations.
func (e *engine) verify(ctx context.Context, n recipe.Node, seq int, scope string) (recipe.Port, *halt) {
	target, ok := e.nodes[n.Target]
	if !ok {
		return "", e.fail(seq, n, scope, failf(recipe.CodeBadInput, "Step %q verifies a missing step.", n.ID))
	}
	targetDoc, found := e.lastApplied(n.Target)
	if !found {
		return "", e.fail(seq, n, scope, failf(recipe.CodeUnknownOutcome, "Step %q has no landed write from %q to check.", n.ID, n.Target))
	}
	obs, h := e.io.verify(ctx, n, target, targetDoc)
	if h != nil {
		return "", e.maybeFail(seq, n, scope, h)
	}
	env := e.vals.with(nil)
	mismatch := ""
	if len(obs.Mismatches) > 0 {
		mismatch = fmt.Sprintf("%v read back different from what was written", obs.Mismatches)
	}
	for _, field := range sortedKeys(n.Expect) {
		if mismatch != "" {
			break
		}
		want, h := e.eval(n.Expect[field], env)
		if h != nil {
			return "", e.fail(seq, n, scope, h)
		}
		if !recipe.Equal(obs.Fields[field], want) {
			mismatch = fmt.Sprintf("%q is %v but should be %v", field, obs.Fields[field], want)
			break
		}
	}
	verified := obs.Applied && mismatch == ""
	out := map[string]any{"verified": verified, "observed": copyMap(obs.Fields)}
	if !verified {
		msg := fmt.Sprintf("Step %q could not confirm the write from %q landed.", n.ID, n.Target)
		if mismatch != "" {
			msg = fmt.Sprintf("Step %q found the write from %q did not land as expected: %s.", n.ID, n.Target, mismatch)
		}
		e.vals.set(n.ID, out)
		e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: out, Message: msg}, string(recipe.CodeUnknownOutcome))
		return "", &halt{code: recipe.CodeUnknownOutcome, message: msg}
	}
	e.verified[n.ID] = out
	e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Output: out}, "")
	return recipe.PortNext, nil
}

// lastApplied is the most recent landed write of a step.
func (e *engine) lastApplied(node string) (stepDoc, bool) {
	for i := len(e.applied) - 1; i >= 0; i-- {
		if e.applied[i].node == node {
			return e.applied[i].doc, true
		}
	}
	return stepDoc{}, false
}

// childStep hands a Use-a-website step to a browser job.
func (e *engine) childStep(ctx context.Context, n recipe.Node, seq int, scope string, env *valueScope) (recipe.Port, *halt) {
	req := e.launch
	req.Node = n.ID
	req.Fields = n.Fields
	objective, h := e.evalText(n.Website.Objective, env)
	if h != nil {
		return "", e.fail(seq, n, scope, h)
	}
	start, h := e.evalText(n.Website.StartURL, env)
	if h != nil {
		return "", e.fail(seq, n, scope, h)
	}
	req.Objective, req.StartURL = objective, start
	out, h := e.io.child(ctx, seq, n, req)
	if h != nil {
		return "", e.maybeFail(seq, n, scope, h)
	}
	doc := stepDoc{Output: out, Applied: n.IsWrite()}
	e.record(seq, n, scope, storage.RecipeStepChild, doc, "")
	if n.IsWrite() {
		e.writes++
		e.applied = append(e.applied, appliedWrite{node: n.ID, doc: doc})
	}
	return recipe.PortNext, nil
}

// compensate takes back landed writes that declared an Undo, newest first.
// Each compensation is itself a judged, fenced write.
func (e *engine) compensate(ctx context.Context) *halt {
	undo := map[string]recipe.Node{}
	for _, n := range e.graph.Nodes {
		if n.Type == recipe.NodeUndo {
			undo[n.Target] = n
		}
	}
	if len(undo) == 0 {
		return nil
	}
	for i := len(e.applied) - 1; i >= 0; i-- {
		w := e.applied[i]
		u, ok := undo[w.node]
		if !ok {
			continue
		}
		e.seq++
		seq := e.seq
		if st, ok := e.led.recorded(seq); ok && st.NodeID == u.ID {
			continue
		}
		env := e.vals.with(nil)
		env.set(w.node, w.doc.Output)
		params, h := e.params(u, env)
		if h != nil {
			return h
		}
		req := recipe.Request{Object: u.Connector.Object, Operation: u.Connector.Operation, Params: params}
		// The undo runs under the write's own repeat strategy.
		call := u
		if call.Write == nil {
			if target, ok := e.nodes[w.node]; ok && target.Write != nil {
				spec := *target.Write
				spec.Amount = ""
				call.Write = &spec
			}
		}
		if _, h := e.io.write(ctx, writeCall{seq: seq, node: call, req: req, compensates: w.node}); h != nil {
			if h.park || h.stop || h.err != nil {
				return h
			}
			// A compensation that fails leaves the rest to a person; the
			// firing already failed for its own reason.
			continue
		}
	}
	return nil
}

// record journals a step and exposes its output to later formulas.
func (e *engine) record(seq int, n recipe.Node, scope, kind string, doc stepDoc, code string) {
	e.vals.set(n.ID, doc.Output)
	raw, err := json.Marshal(doc)
	if err != nil {
		raw = []byte("{}")
	}
	e.led.record(storage.RecipeStep{Seq: seq, NodeID: n.ID, Scope: scope, Kind: kind, Output: raw, ErrorCode: code})
}

// fail journals a failed step so a replay fails at the same place, and
// returns the halt.
func (e *engine) fail(seq int, n recipe.Node, scope string, h *halt) *halt {
	e.record(seq, n, scope, storage.RecipeStepStep, stepDoc{Message: h.message}, string(h.code))
	return h
}

// maybeFail journals a failure but passes parks, stops, and infrastructure
// errors through untouched.
func (e *engine) maybeFail(seq int, n recipe.Node, scope string, h *halt) *halt {
	if h.park || h.stop || h.err != nil {
		return h
	}
	return e.fail(seq, n, scope, h)
}

func (e *engine) eval(src string, env *valueScope) (any, *halt) {
	x, err := recipe.ParseExpr(src)
	if err != nil {
		return nil, failf(recipe.CodeBadInput, "%s", err.Error())
	}
	v, err := x.Eval(env)
	if err != nil {
		return nil, failf(recipe.CodeBadInput, "%s", err.Error())
	}
	return v, nil
}

// preconditions refuses inputs the action's contract does not accept,
// before any step reads or writes.
func (e *engine) preconditions(entry recipe.Node, inputs map[string]any) *halt {
	if e.graph.Contract == nil {
		return nil
	}
	env := newValueScope()
	env.set(entry.ID, inputs)
	for _, p := range e.graph.Contract.Preconditions {
		ok, h := e.evalBool(p.Formula, env)
		if h != nil {
			return h
		}
		if !ok {
			return failf(recipe.CodeRejected, "%s", p.Message)
		}
	}
	return nil
}

// params evaluates a connector step's Match and Values into the connector's
// own parameters. Both are keyed by parameter name; a dotted key nests, so
// "values.Amount" fills the Amount column of a row's values. Match is applied
// first, so a value of the same name wins. A formula that gives nothing
// leaves its parameter out.
func (e *engine) params(n recipe.Node, env *valueScope) (map[string]any, *halt) {
	out := map[string]any{}
	for _, m := range []map[string]string{n.Match, n.Values} {
		vals, h := e.evalMap(m, env)
		if h != nil {
			return nil, h
		}
		for _, key := range sortedKeys(vals) {
			// An empty value is not sent: an optional input left out is
			// absent for the connector, not blank.
			if vals[key] == nil {
				continue
			}
			if h := setPath(out, key, vals[key]); h != nil {
				return nil, h
			}
		}
	}
	return out, nil
}

// setPath sets a dotted key in a nested map.
func setPath(m map[string]any, key string, v any) *halt {
	parts := strings.Split(key, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			if _, taken := m[p]; taken {
				return failf(recipe.CodeBadInput, "%q is both a value and a group of values.", p)
			}
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	last := parts[len(parts)-1]
	if _, isGroup := m[last].(map[string]any); isGroup {
		return failf(recipe.CodeBadInput, "%q is both a value and a group of values.", last)
	}
	m[last] = v
	return nil
}

// repeatKey evaluates a write's business key. Empty means the step declared
// none, and the write is only deduplicated within its firing.
func (e *engine) repeatKey(n recipe.Node, env *valueScope) (string, *halt) {
	if n.Write == nil || n.Write.Key == "" {
		return "", nil
	}
	v, h := e.eval(n.Write.Key, env)
	if h != nil {
		return "", h
	}
	key := recipe.RenderText(v)
	if key == "" {
		return "", failf(recipe.CodeBadInput, "The repeat key for step %q is empty.", n.ID)
	}
	return key, nil
}

func (e *engine) evalMap(m map[string]string, env *valueScope) (map[string]any, *halt) {
	out := make(map[string]any, len(m))
	for _, key := range sortedKeys(m) {
		v, h := e.eval(m[key], env)
		if h != nil {
			return nil, h
		}
		out[key] = v
	}
	return out, nil
}

func (e *engine) evalBool(src string, env *valueScope) (bool, *halt) {
	v, h := e.eval(src, env)
	if h != nil {
		return false, h
	}
	b, _ := v.(bool)
	return b, nil
}

func (e *engine) evalText(src string, env *valueScope) (string, *halt) {
	v, h := e.eval(src, env)
	if h != nil {
		return "", h
	}
	s, _ := v.(string)
	return s, nil
}

// evalItems evaluates a For-each's list and applies its fan-out cap: more
// items than the cap stops the firing rather than silently dropping work.
func (e *engine) evalItems(n recipe.Node, env *valueScope) ([]any, *halt) {
	v, h := e.eval(n.Items, env)
	if h != nil {
		return nil, h
	}
	items, _ := v.([]any)
	limit := n.MaxItems
	if limit <= 0 {
		limit = recipe.DefaultForEachItems
	}
	if limit > recipe.MaxForEachItems {
		limit = recipe.MaxForEachItems
	}
	if len(items) > limit {
		return nil, failf(recipe.CodeRejected, "Step %q got %d items, more than its limit of %d, so the firing stopped before touching any.", n.ID, len(items), limit)
	}
	return items, nil
}

func (e *engine) waitUntil(n recipe.Node, env *valueScope) (time.Time, *halt) {
	if n.Wait.Minutes > 0 {
		return e.io.now().Add(time.Duration(n.Wait.Minutes) * time.Minute).UTC(), nil
	}
	s, h := e.evalText(n.Wait.Until, env)
	if h != nil {
		return time.Time{}, h
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, failf(recipe.CodeBadInput, "Step %q could not read %q as a date.", n.ID, s)
}

// ioHalt maps an infrastructure error to a halt. A lost lease or a canceled
// context is not a failure of the firing; the driver unwinds on it.
func ioHalt(err error) *halt {
	return &halt{err: err}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
