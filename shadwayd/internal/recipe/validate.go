package recipe

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Severity says whether a problem blocks publishing.
type Severity string

// The severities. An error blocks publishing; a warning is shown but does not.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Problem is one thing wrong with a graph, said the way a builder would want
// to hear it. Node names the step it concerns (empty for the graph as a
// whole); Field narrows it to one setting.
type Problem struct {
	Node     string   `json:"node,omitempty"`
	Field    string   `json:"field,omitempty"`
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
}

// Report is the outcome of validating a graph.
type Report struct {
	Problems []Problem `json:"problems"`
}

// OK reports whether the graph may be published: no error-level problems.
func (r Report) OK() bool {
	for _, p := range r.Problems {
		if p.Severity == SeverityError {
			return false
		}
	}
	return true
}

// Errors returns the error-level problems.
func (r Report) Errors() []Problem {
	var out []Problem
	for _, p := range r.Problems {
		if p.Severity == SeverityError {
			out = append(out, p)
		}
	}
	return out
}

// Options supplies facts from outside the graph. Every field is optional; a nil
// lookup skips the checks it enables, so a graph can be validated offline.
type Options struct {
	// Objects returns the fields of a connector object, so writes can be
	// checked against the target's real fields. ok is false for an object the
	// connector does not have.
	Objects func(connector, object string) (fields []Field, ok bool)
	// Connectors reports whether a connector id is known and buildable.
	Connectors func(connector string) (available, known bool)
	// Facts reads a connector operation's manifest facts, so a step naming an
	// operation the app does not offer is reported.
	Facts ConnectorFacts
	// Actions returns a published action a Use-action step can run, so its
	// inputs are checked. ok is false for an action that does not exist.
	Actions func(name string) (ActionShape, bool)
}

// ActionShape is what a Use-action step needs to know about the action it
// runs: the inputs it takes and the values it returns.
type ActionShape struct {
	Inputs  []Field
	Outputs []Field
}

var (
	nodeIDPattern    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	fieldNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	capabilityName   = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	clockPattern     = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

// reservedIDs cannot name a node: formulas would read them as literals or
// keywords.
var reservedIDs = []string{"true", "false", "null", "and", "or", "not"}

// Validate checks a graph for the kind of recipe it defines and reports every
// problem it finds. It never stops at the first one: a builder fixing a graph
// wants the whole list.
func Validate(kind Kind, g Graph, opts Options) Report {
	v := &validator{kind: kind, g: g, opts: opts, byID: map[string]Node{}}
	v.run()
	return Report{Problems: v.problems}
}

type validator struct {
	kind     Kind
	g        Graph
	opts     Options
	byID     map[string]Node
	out      map[string][]Edge // edges by from
	in       map[string][]Edge // edges by to
	problems []Problem

	// derived once the structure is sound
	order     []string            // topological order from the entry
	ancestors map[string][]string // node -> every node that can precede it
	bodyOf    map[string]string   // node -> innermost enclosing for-each
	outputs   map[string]map[string]FieldType
	items     map[string]map[string]FieldType // for-each -> declared item fields
	open      map[string]bool                 // look-ups whose records may hold any field
}

func (v *validator) errorf(node, field, format string, args ...any) {
	v.problems = append(v.problems, Problem{Node: node, Field: field, Severity: SeverityError, Message: fmt.Sprintf(format, args...)})
}

func (v *validator) warnf(node, field, format string, args ...any) {
	v.problems = append(v.problems, Problem{Node: node, Field: field, Severity: SeverityWarning, Message: fmt.Sprintf(format, args...)})
}

func (v *validator) run() {
	if !v.kind.Valid() {
		v.errorf("", "kind", "A recipe must be an action or an automation.")
		return
	}
	if !v.structure() {
		return
	}
	entry, ok := v.entry()
	if !ok {
		return
	}
	if !v.acyclic() {
		return
	}
	v.reachability(entry)
	v.loops()
	v.types()
	for _, id := range v.order {
		v.node(v.byID[id])
	}
	for _, n := range v.g.Nodes {
		if n.Type == NodeUndo {
			v.node(n)
		}
	}
	v.writes()
	v.contract(entry)
}

// contract checks what the action states about its promise: preconditions
// read only the inputs and say what is wrong, guarantees rest on values a
// write actually sets, and every fixed value a change puts in a record is
// stated by a guarantee. The last needs connector facts, which say which
// parameters are locations; without them it is skipped.
func (v *validator) contract(entry string) {
	spec := v.g.Contract
	if spec != nil && v.kind != KindAction && (len(spec.Preconditions) > 0 || len(spec.Guarantees) > 0) {
		v.errorf("", "contract", "Only an action has a contract.")
		return
	}
	if spec != nil {
		env := &typeScope{outputs: map[string]map[string]FieldType{}, items: map[string]map[string]FieldType{}, hidden: map[string]map[string]bool{}}
		if outs, ok := v.outputs[entry]; ok {
			env.outputs[entry] = outs
		}
		for i, p := range spec.Preconditions {
			path := fmt.Sprintf("contract.preconditions[%d]", i)
			if strings.TrimSpace(p.Formula) == "" {
				v.errorf("", path, "A precondition needs a yes/no formula over the inputs.")
				continue
			}
			if t, ok := v.expr(Node{}, path, p.Formula, env); ok && t != TypeBoolean && t != TypeAny {
				v.errorf("", path, "A precondition must be yes/no, but this gives %s.", t.label())
			}
			if strings.TrimSpace(p.Message) == "" {
				v.errorf("", path, "Say what is wrong when this precondition fails.")
			}
		}
		for i, gu := range spec.Guarantees {
			path := fmt.Sprintf("contract.guarantees[%d]", i)
			n, ok := v.byID[gu.Write]
			switch {
			case strings.TrimSpace(gu.Statement) == "":
				v.errorf("", path, "State the guarantee in plain words.")
			case !ok || !(n.IsWrite() || n.Type == NodeUseAction):
				v.errorf("", path, "%q is not a step that changes anything, so it can't carry a guarantee.", gu.Write)
			case len(gu.Fields) == 0:
				v.errorf("", path, "Name the values of %q this guarantee rests on.", gu.Write)
			default:
				for _, f := range gu.Fields {
					if _, set := n.Values[f]; !set && !(n.Type == NodeUseWebsite && f == "objective") {
						v.errorf(gu.Write, path, "%q doesn't set %q.", gu.Write, f)
					}
				}
			}
		}
	}
	if v.opts.Facts == nil {
		return
	}
	stated := map[[2]string]bool{}
	if spec != nil {
		for _, gu := range spec.Guarantees {
			for _, f := range gu.Fields {
				stated[[2]string{gu.Write, f}] = true
			}
		}
	}
	for _, fv := range fixedContent(v.g, v.opts.Facts) {
		if !stated[[2]string{fv.node, fv.key}] {
			v.errorf(fv.node, "values."+fv.key, "%q is always %s. Say what that promises in a guarantee, or take it from an input.", fv.key, fv.formula)
		}
	}
}

// structure checks ids, types, edge endpoints, and ports.
func (v *validator) structure() bool {
	sound := true
	if len(v.g.Nodes) == 0 {
		v.errorf("", "nodes", "Add at least one step.")
		return false
	}
	if len(v.g.Nodes) > MaxNodes {
		v.errorf("", "nodes", "A recipe can have at most %d steps; this one has %d.", MaxNodes, len(v.g.Nodes))
		return false
	}
	if len(v.g.Edges) > MaxEdges {
		v.errorf("", "edges", "A recipe can have at most %d connections; this one has %d.", MaxEdges, len(v.g.Edges))
		return false
	}
	if len(v.g.Notes) > MaxNotes {
		v.errorf("", "notes", "A canvas can have at most %d notes; this one has %d.", MaxNotes, len(v.g.Notes))
	}
	for _, n := range v.g.Nodes {
		if len(n.UI) > MaxUIEntries {
			v.errorf(n.ID, "ui", "A step can keep at most %d editor settings.", MaxUIEntries)
		}
	}
	for _, n := range v.g.Nodes {
		switch {
		case !nodeIDPattern.MatchString(n.ID):
			v.errorf(n.ID, "id", "Step id %q must start with a lowercase letter and use only lowercase letters, digits, and underscores.", n.ID)
			sound = false
		case slices.Contains(reservedIDs, n.ID):
			v.errorf(n.ID, "id", "%q is a reserved word and cannot name a step.", n.ID)
			sound = false
		}
		if _, dup := v.byID[n.ID]; dup {
			v.errorf(n.ID, "id", "Two steps share the id %q.", n.ID)
			sound = false
		}
		if !n.Type.Valid() {
			v.errorf(n.ID, "type", "%q is not a kind of step.", n.Type)
			sound = false
		}
		v.byID[n.ID] = n
	}
	if !sound {
		return false
	}
	v.out = map[string][]Edge{}
	v.in = map[string][]Edge{}
	seenPort := map[string]bool{}
	for _, e := range v.g.Edges {
		from, okFrom := v.byID[e.From]
		_, okTo := v.byID[e.To]
		switch {
		case !okFrom || !okTo:
			v.errorf(e.From, "edges", "A connection from %q to %q points at a step that does not exist.", e.From, e.To)
			sound = false
			continue
		case e.From == e.To:
			v.errorf(e.From, "edges", "A step cannot connect to itself.")
			sound = false
			continue
		case !slices.Contains(portsFor(from.Type), e.port()):
			v.errorf(e.From, "edges", "This %s step has no %q exit.", stepLabel(from.Type), e.port())
			sound = false
			continue
		}
		key := e.From + "\x00" + string(e.port())
		if seenPort[key] {
			v.errorf(e.From, "edges", "The %q exit of this step is connected more than once; a step leads to one next step per exit.", e.port())
			sound = false
			continue
		}
		seenPort[key] = true
		v.out[e.From] = append(v.out[e.From], e)
		v.in[e.To] = append(v.in[e.To], e)
	}
	return sound
}

// entry checks the recipe starts where its kind requires.
func (v *validator) entry() (string, bool) {
	var triggers, inputs []string
	for _, n := range v.g.Nodes {
		switch n.Type {
		case NodeTrigger:
			triggers = append(triggers, n.ID)
		case NodeInputs:
			inputs = append(inputs, n.ID)
		}
	}
	var entry string
	switch v.kind {
	case KindAutomation:
		if len(inputs) > 0 {
			v.errorf(inputs[0], "type", "An automation starts from a trigger, not from inputs.")
			return "", false
		}
		if len(triggers) != 1 {
			v.errorf("", "nodes", "An automation needs exactly one trigger; it has %d.", len(triggers))
			return "", false
		}
		entry = triggers[0]
	default:
		if len(triggers) > 0 {
			v.errorf(triggers[0], "type", "An action starts from its inputs; only an automation has a trigger.")
			return "", false
		}
		if len(inputs) != 1 {
			v.errorf("", "nodes", "An action needs exactly one inputs step; it has %d.", len(inputs))
			return "", false
		}
		entry = inputs[0]
	}
	if len(v.in[entry]) > 0 {
		v.errorf(entry, "edges", "Nothing can lead into the starting step.")
		return "", false
	}
	return entry, true
}

// acyclic rejects a loop in the connections and fixes a topological order.
func (v *validator) acyclic() bool {
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var post []string
	var cyclic bool
	var visit func(id string)
	visit = func(id string) {
		color[id] = grey
		for _, e := range v.out[id] {
			switch color[e.To] {
			case grey:
				if !cyclic {
					v.errorf(e.To, "edges", "The steps loop back on themselves at %q. Use a For-each step to repeat work.", e.To)
				}
				cyclic = true
			case white:
				visit(e.To)
			}
		}
		color[id] = black
		post = append(post, id)
	}
	for _, n := range v.g.Nodes {
		if color[n.ID] == white {
			visit(n.ID)
		}
	}
	if cyclic {
		return false
	}
	slices.Reverse(post)
	v.order = post
	return true
}

// reachability requires every step but an Undo to be reachable from the entry
// and an Undo to stand apart from the main path.
func (v *validator) reachability(entry string) {
	seen := map[string]bool{entry: true}
	stack := []string{entry}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, e := range v.out[id] {
			if !seen[e.To] {
				seen[e.To] = true
				stack = append(stack, e.To)
			}
		}
	}
	order := v.order[:0:0]
	for _, id := range v.order {
		n := v.byID[id]
		if n.Type == NodeUndo {
			if len(v.in[id]) > 0 || len(v.out[id]) > 0 {
				v.errorf(id, "edges", "An Undo step runs only when a write is taken back, so it cannot be connected into the main path.")
			}
			continue
		}
		if !seen[id] {
			v.errorf(id, "edges", "This step can never run: nothing leads to it from the start.")
			continue
		}
		order = append(order, id)
	}
	v.order = order

	v.ancestors = map[string][]string{}
	for _, id := range v.order {
		set := map[string]bool{}
		for _, e := range v.in[id] {
			set[e.From] = true
			for _, a := range v.ancestors[e.From] {
				set[a] = true
			}
		}
		anc := make([]string, 0, len(set))
		for a := range set {
			anc = append(anc, a)
		}
		slices.Sort(anc)
		v.ancestors[id] = anc
	}
}

// loops works out each For-each's body (everything reachable from its "each"
// exit) and requires the body to be closed: no step outside the loop may lead
// into it, so a body step always runs once per item and never on its own.
func (v *validator) loops() {
	v.bodyOf = map[string]string{}
	// Outer loops first, so an inner loop's body overwrites its steps' owner.
	for _, id := range v.order {
		n := v.byID[id]
		if n.Type != NodeForEach {
			continue
		}
		start, ok := v.next(id, PortEach)
		if !ok {
			v.errorf(id, "edges", "Connect the \"each\" exit to the steps to repeat for every item.")
			continue
		}
		body := v.reachableFrom(start)
		for member := range body {
			for _, e := range v.in[member] {
				if e.From == id && e.port() == PortEach {
					continue
				}
				if !body[e.From] {
					v.errorf(member, "edges", "Step %q is inside the %q loop, so only steps in that loop can lead to it.", member, id)
				}
			}
			v.bodyOf[member] = id
		}
	}
}

func (v *validator) next(id string, port Port) (string, bool) {
	for _, e := range v.out[id] {
		if e.port() == port {
			return e.To, true
		}
	}
	return "", false
}

func (v *validator) reachableFrom(start string) map[string]bool {
	seen := map[string]bool{start: true}
	stack := []string{start}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, e := range v.out[id] {
			if !seen[e.To] {
				seen[e.To] = true
				stack = append(stack, e.To)
			}
		}
	}
	return seen
}

// inLoop reports whether node sits inside the body of loop (at any depth).
func (v *validator) inLoop(node, loop string) bool {
	for owner, ok := v.bodyOf[node]; ok; owner, ok = v.bodyOf[owner] {
		if owner == loop {
			return true
		}
	}
	return false
}

// types computes each node's output types in order, so formulas downstream
// check against what upstream steps really produce.
func (v *validator) types() {
	v.outputs = map[string]map[string]FieldType{}
	v.items = map[string]map[string]FieldType{}
	v.open = map[string]bool{}
	for _, id := range v.order {
		n := v.byID[id]
		env := v.scope(id)
		v.outputs[id] = outputTypes(n, env)
		if op, _ := connectorOp(n); n.Connector != nil && v.opts.Facts != nil && op != "" && op != OpCall {
			// A look-up hands later steps its first record's fields, and a
			// create or update the record it left, so they may read whatever
			// the app's records carry.
			if facts, ok := v.opts.Facts(n.Connector.Connector, n.Connector.Object, op, ""); ok {
				for name, t := range facts.Returns {
					if _, declared := v.outputs[id][name]; !declared {
						v.outputs[id][name] = t
					}
				}
				v.open[id] = facts.Open
			}
		}
		if n.Type == NodeUseAction && v.opts.Actions != nil {
			// What the action returns is known from its published contract,
			// so later steps may read it without redeclaring it.
			if shape, ok := v.opts.Actions(n.Action); ok {
				for _, f := range shape.Outputs {
					if _, declared := v.outputs[id][f.Name]; !declared {
						v.outputs[id][f.Name] = f.Type
					}
				}
			}
		}
		if n.Type == NodeForEach && len(n.Fields) > 0 {
			v.items[id] = fieldTypes(n.Fields)
		}
	}
}

// scope is the type environment a node's formulas see: the outputs of every
// step that can precede it, with a loop's item visible only inside the loop.
func (v *validator) scope(id string) *typeScope {
	s := &typeScope{outputs: map[string]map[string]FieldType{}, items: map[string]map[string]FieldType{}, hidden: map[string]map[string]bool{}, open: map[string]bool{}}
	for _, a := range v.ancestors[id] {
		if outs, ok := v.outputs[a]; ok {
			s.outputs[a] = outs
		}
		s.open[a] = v.open[a]
		if v.byID[a].Type == NodeForEach {
			if items, ok := v.items[a]; ok {
				s.items[a] = items
			}
			if !v.inLoop(id, a) {
				s.hidden[a] = map[string]bool{"item": true, "index": true}
			}
		}
	}
	return s
}

// selfScope sees only the node's own outputs, for a trigger filter.
func selfScope(n Node) *typeScope {
	return &typeScope{outputs: map[string]map[string]FieldType{n.ID: fieldTypes(n.Fields)}}
}

// node checks one step's own configuration.
func (v *validator) node(n Node) {
	env := v.scope(n.ID)
	switch n.Type {
	case NodeTrigger:
		v.trigger(n)
	case NodeInputs:
		v.fields(n, "fields", n.Fields)
	case NodeLookUp:
		if v.connector(n, true) {
			v.offered(n)
			v.exprMap(n, "match", n.Match, env, v.objectFields(n))
			v.exprMap(n, "values", n.Values, env, nil)
		}
		v.fields(n, "fields", n.Fields)
	case NodeCreate:
		if v.connector(n, true) {
			v.offered(n)
			v.filesWithContent(n)
			v.requireMap(n, "values", n.Values, "Map at least one value to write.")
			v.exprMap(n, "values", n.Values, env, v.objectFields(n))
			v.requiredTargets(n)
		}
		v.fields(n, "fields", n.Fields)
	case NodeUpdate:
		if v.connector(n, true) {
			v.offered(n)
			v.requireMap(n, "match", n.Match, "Say which record to update.")
			v.requireMap(n, "values", n.Values, "Map at least one value to change.")
			v.exprMap(n, "match", n.Match, env, v.objectFields(n))
			v.exprMap(n, "values", n.Values, env, v.objectFields(n))
		}
		v.fields(n, "fields", n.Fields)
	case NodeDelete:
		if v.connector(n, true) {
			v.offered(n)
			v.requireMap(n, "match", n.Match, "Say which record to delete.")
			v.exprMap(n, "match", n.Match, env, v.objectFields(n))
		}
	case NodeCallAPI:
		if v.connector(n, false) {
			if n.Connector.Operation == "" {
				v.errorf(n.ID, "connector.operation", "Name the %s operation this step calls.", n.Connector.Connector)
			} else {
				v.offered(n)
			}
			v.exprMap(n, "values", n.Values, env, nil)
		}
		v.fields(n, "fields", n.Fields)
	case NodeUseWebsite:
		v.website(n, env)
	case NodeMap:
		v.requireMap(n, "values", n.Values, "Add at least one value to compute.")
		v.namedExprs(n, "values", n.Values, env)
	case NodeIf:
		v.condition(n, env)
		if len(v.out[n.ID]) == 0 {
			v.warnf(n.ID, "edges", "Neither branch of this decision leads anywhere, so the firing ends here either way.")
		}
	case NodeForEach:
		v.forEach(n, env)
	case NodeCheck:
		v.condition(n, env)
		if strings.TrimSpace(n.Message) == "" {
			v.errorf(n.ID, "message", "Say what went wrong when this check fails.")
		}
	case NodeWait:
		v.wait(n, env)
	case NodeUseAction:
		v.useAction(n, env)
	case NodeVerify:
		v.verify(n, env)
	case NodeUndo:
		v.undo(n)
	case NodeOutput:
		v.requireMap(n, "values", n.Values, "Name at least one value to return.")
		v.namedExprs(n, "values", n.Values, env)
	}
}

// offered reports a connector step whose operation the app does not offer.
func (v *validator) offered(n Node) {
	if v.opts.Facts == nil {
		return
	}
	op, operation := connectorOp(n)
	if _, ok := v.opts.Facts(n.Connector.Connector, n.Connector.Object, op, operation); ok {
		return
	}
	if op == OpCall {
		v.errorf(n.ID, "connector.operation", "%s has no operation %q.", n.Connector.Connector, operation)
		return
	}
	v.errorf(n.ID, "connector.object", "%s can't %s %q.", n.Connector.Connector, op, n.Connector.Object)
}

// useAction checks a step that runs another action: the action exists and
// every input it requires is given a value of the right type.
func (v *validator) useAction(n Node, env *typeScope) {
	if strings.TrimSpace(n.Action) == "" {
		v.errorf(n.ID, "action", "Name the action this step runs.")
		return
	}
	var target map[string]Field
	if v.opts.Actions != nil {
		shape, ok := v.opts.Actions(n.Action)
		if !ok {
			v.errorf(n.ID, "action", "There is no published action %q.", n.Action)
			return
		}
		target = make(map[string]Field, len(shape.Inputs))
		for _, f := range shape.Inputs {
			target[f.Name] = f
			if _, mapped := n.Values[f.Name]; f.Required && !mapped {
				v.errorf(n.ID, "values."+f.Name, "%q needs %q, so map a value to it.", n.Action, f.Name)
			}
		}
	}
	for _, key := range sortedKeys(n.Values) {
		path := "values." + key
		got, ok := v.expr(n, path, n.Values[key], env)
		if !ok || target == nil {
			continue
		}
		want, known := target[key]
		if !known {
			v.errorf(n.ID, path, "%q takes no input %q.", n.Action, key)
			continue
		}
		if !want.Type.Accepts(got) {
			v.errorf(n.ID, path, "%q expects %s, but the formula gives %s.", key, want.Type.label(), got.label())
		}
	}
}

func (v *validator) trigger(n Node) {
	v.fields(n, "fields", n.Fields)
	t := n.Trigger
	if t == nil {
		v.errorf(n.ID, "trigger", "Choose what starts this automation.")
		return
	}
	switch t.Kind {
	case TriggerSchedule:
		v.schedule(n, t.Schedule)
	case TriggerWebhook, TriggerPoll:
		if t.Connector == "" || t.Object == "" {
			v.errorf(n.ID, "trigger", "Choose the connected app and what in it starts this automation.")
		} else {
			v.knownConnector(n, t.Connector)
		}
		if t.PollMinutes != 0 && (t.PollMinutes < 5 || t.PollMinutes > 1440) {
			v.errorf(n.ID, "trigger.poll_minutes", "Check for new items every 5 to 1440 minutes.")
		}
	case TriggerEmail, TriggerSMS, TriggerManual:
	default:
		v.errorf(n.ID, "trigger.kind", "%q is not a trigger. Use schedule, webhook, poll, email, sms, or manual.", t.Kind)
		return
	}
	if t.ItemID != "" && !slices.ContainsFunc(n.Fields, func(f Field) bool { return f.Name == t.ItemID }) {
		v.errorf(n.ID, "trigger.item_id", "The item id %q is not one of this trigger's fields.", t.ItemID)
	}
	if t.Filter != "" {
		v.boolExpr(n, "trigger.filter", t.Filter, selfScope(n))
	}
}

func (v *validator) schedule(n Node, s *ScheduleSpec) {
	if s == nil {
		v.errorf(n.ID, "trigger.schedule", "Say how often this automation runs.")
		return
	}
	switch {
	case s.EveryMinutes != 0 && s.At != "":
		v.errorf(n.ID, "trigger.schedule", "Choose either an interval or a time of day, not both.")
	case s.EveryMinutes != 0:
		if s.EveryMinutes < 5 || s.EveryMinutes > 525600 {
			v.errorf(n.ID, "trigger.schedule.every_minutes", "Run at most every 5 minutes and at least once a year.")
		}
	case s.At != "":
		if !clockPattern.MatchString(s.At) {
			v.errorf(n.ID, "trigger.schedule.at", "Write the time of day as HH:MM, like 09:30.")
		}
	default:
		v.errorf(n.ID, "trigger.schedule", "Say how often this automation runs.")
	}
	for _, d := range s.Weekdays {
		if d < 0 || d > 6 {
			v.errorf(n.ID, "trigger.schedule.weekdays", "Weekdays are 0 (Sunday) to 6 (Saturday).")
			break
		}
	}
	if s.Timezone != "" {
		if _, err := time.LoadLocation(s.Timezone); err != nil {
			v.errorf(n.ID, "trigger.schedule.timezone", "%q is not a time zone Shadway knows.", s.Timezone)
		}
	}
}

// connector checks a connector node names its system (and object, when the
// node works on records). It reports whether field checks can proceed.
func (v *validator) connector(n Node, needObject bool) bool {
	c := n.Connector
	if c == nil || c.Connector == "" {
		v.errorf(n.ID, "connector", "Choose the connected app this step uses.")
		return false
	}
	if needObject && c.Object == "" {
		v.errorf(n.ID, "connector.object", "Choose what in %s this step works on.", c.Connector)
		return false
	}
	return v.knownConnector(n, c.Connector)
}

func (v *validator) knownConnector(n Node, id string) bool {
	if v.opts.Connectors == nil {
		return true
	}
	available, known := v.opts.Connectors(id)
	switch {
	case !known:
		v.errorf(n.ID, "connector", "%q is not an app Shadway connects to.", id)
		return false
	case !available:
		v.errorf(n.ID, "connector", "%q isn't available yet. Use a website step, a web request, or a file hand-off instead.", id)
		return false
	}
	return true
}

// objectFields returns the target object's fields by name, or nil when no
// catalog is wired or the object is unknown (reported here).
func (v *validator) objectFields(n Node) map[string]Field {
	if n.Connector == nil {
		return nil
	}
	if v.opts.Objects == nil {
		return v.takes(n)
	}
	fields, ok := v.opts.Objects(n.Connector.Connector, n.Connector.Object)
	if !ok {
		v.errorf(n.ID, "connector.object", "%s has no %q.", n.Connector.Connector, n.Connector.Object)
		return nil
	}
	out := make(map[string]Field, len(fields))
	for _, f := range fields {
		out[f.Name] = f
	}
	return out
}

// filesWithContent checks that every file a write sends comes from a step
// that read the files' content: a look-up whose app reads content only when
// asked, and was not asked, hands on files that would arrive empty.
func (v *validator) filesWithContent(n Node) {
	op, operation := connectorOp(n)
	if v.opts.Facts == nil || n.Connector == nil || op == "" || op == OpLookup {
		return
	}
	facts, ok := v.opts.Facts(n.Connector.Connector, n.Connector.Object, op, operation)
	if !ok {
		return
	}
	for _, key := range sortedKeys(n.Values) {
		if !facts.Files[key] {
			continue
		}
		from, _, _ := strings.Cut(strings.TrimSpace(n.Values[key]), ".")
		src, ok := v.byID[from]
		if !ok || src.Type != NodeLookUp || src.Connector == nil {
			continue
		}
		srcFacts, ok := v.opts.Facts(src.Connector.Connector, src.Connector.Object, OpLookup, "")
		if !ok || srcFacts.ContentSwitch == "" {
			continue
		}
		on := src.Values[srcFacts.ContentSwitch]
		if on == "" {
			on = src.Match[srcFacts.ContentSwitch]
		}
		if strings.TrimSpace(on) != "true" {
			v.errorf(n.ID, "values."+key, "%q reads files without their content, so they would arrive empty. Set %s to true on %q.", from, srcFacts.ContentSwitch, from)
		}
	}
}

// takes is what the step's operation accepts, from the app's manifest. An
// object whose fields come from the account (a sheet's columns) is not
// checked: any column may be set.
func (v *validator) takes(n Node) map[string]Field {
	op, operation := connectorOp(n)
	if v.opts.Facts == nil || op == "" {
		return nil
	}
	facts, ok := v.opts.Facts(n.Connector.Connector, n.Connector.Object, op, operation)
	if !ok || facts.Open || len(facts.Takes) == 0 {
		return nil
	}
	out := make(map[string]Field, len(facts.Takes))
	for name, t := range facts.Takes {
		out[name] = Field{Name: name, Type: t}
	}
	return out
}

// requiredTargets reports target fields the object requires that a create
// leaves unmapped.
func (v *validator) requiredTargets(n Node) {
	target := v.objectFields(n)
	names := make([]string, 0, len(target))
	for name, f := range target {
		if f.Required {
			if _, mapped := n.Values[name]; !mapped {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	for _, name := range names {
		v.errorf(n.ID, "values."+name, "%q is required by %s, so map a value to it.", name, n.Connector.Object)
	}
}

func (v *validator) requireMap(n Node, field string, m map[string]string, msg string) {
	if len(m) == 0 {
		v.errorf(n.ID, field, "%s", msg)
	}
}

// exprMap checks each formula of a write or match against the target field's
// type, when the target is known.
func (v *validator) exprMap(n Node, field string, m map[string]string, env *typeScope, target map[string]Field) {
	for _, key := range sortedKeys(m) {
		path := field + "." + key
		if strings.TrimSpace(key) == "" || len(key) > 200 {
			v.errorf(n.ID, field, "Every mapped field needs a name of at most 200 characters.")
			continue
		}
		got, ok := v.expr(n, path, m[key], env)
		if !ok || target == nil {
			continue
		}
		want, known := target[key]
		if !known {
			// A dotted key fills part of a record field ("values.Amount").
			if parent, _, dotted := strings.Cut(key, "."); dotted {
				if _, ok := target[parent]; ok {
					continue
				}
			}
			v.errorf(n.ID, path, "%s has no field %q.", n.Connector.Object, key)
			continue
		}
		if !want.Type.Accepts(got) {
			v.errorf(n.ID, path, "%q expects %s, but the formula gives %s.", key, want.Type.label(), got.label())
		}
	}
}

// namedExprs checks formulas whose keys become names downstream formulas use.
func (v *validator) namedExprs(n Node, field string, m map[string]string, env *typeScope) {
	for _, key := range sortedKeys(m) {
		if !fieldNamePattern.MatchString(key) {
			v.errorf(n.ID, field+"."+key, "The name %q must start with a letter and use only letters, digits, and underscores.", key)
			continue
		}
		v.expr(n, field+"."+key, m[key], env)
	}
}

// expr parses and type-checks one formula, reporting the problem against path.
func (v *validator) expr(n Node, path, src string, env TypeEnv) (FieldType, bool) {
	e, err := ParseExpr(src)
	if err != nil {
		v.errorf(n.ID, path, "%s", err.Error())
		return "", false
	}
	t, err := e.Check(env)
	if err != nil {
		v.errorf(n.ID, path, "%s", err.Error())
		return "", false
	}
	return t, true
}

func (v *validator) boolExpr(n Node, path, src string, env TypeEnv) {
	if t, ok := v.expr(n, path, src, env); ok && !TypeBoolean.Accepts(t) {
		v.errorf(n.ID, path, "This must be a yes/no formula, but it gives %s.", t.label())
	}
}

func (v *validator) condition(n Node, env *typeScope) {
	if strings.TrimSpace(n.Condition) == "" {
		v.errorf(n.ID, "condition", "Write the yes/no test this step makes.")
		return
	}
	v.boolExpr(n, "condition", n.Condition, env)
}

func (v *validator) forEach(n Node, env *typeScope) {
	if strings.TrimSpace(n.Items) == "" {
		v.errorf(n.ID, "items", "Choose the list to go through.")
	} else if t, ok := v.expr(n, "items", n.Items, env); ok && !TypeList.Accepts(t) {
		v.errorf(n.ID, "items", "A For-each goes through a list, but this gives %s.", t.label())
	}
	if n.MaxItems < 0 || n.MaxItems > MaxForEachItems {
		v.errorf(n.ID, "max_items", "A For-each can handle at most %d items per firing.", MaxForEachItems)
	}
	v.fields(n, "fields", n.Fields)
}

func (v *validator) wait(n Node, env *typeScope) {
	w := n.Wait
	switch {
	case w == nil || (w.Minutes == 0 && strings.TrimSpace(w.Until) == ""):
		v.errorf(n.ID, "wait", "Say how long to wait, or until when.")
	case w.Minutes != 0 && w.Until != "":
		v.errorf(n.ID, "wait", "Choose either a number of minutes or a date to wait until, not both.")
	case w.Minutes != 0:
		if w.Minutes < 1 || w.Minutes > 525600 {
			v.errorf(n.ID, "wait.minutes", "Wait between 1 minute and 1 year.")
		}
	default:
		if t, ok := v.expr(n, "wait.until", w.Until, env); ok && !TypeDate.Accepts(t) {
			v.errorf(n.ID, "wait.until", "Waiting until needs a date, but this gives %s.", t.label())
		}
	}
}

func (v *validator) website(n Node, env *typeScope) {
	w := n.Website
	if w == nil || strings.TrimSpace(w.StartURL) == "" || strings.TrimSpace(w.Objective) == "" {
		v.errorf(n.ID, "website", "Give the website step a starting address and what to do there.")
		return
	}
	for _, f := range []struct{ field, src string }{
		{"website.start_url", w.StartURL},
		{"website.objective", w.Objective},
	} {
		if t, ok := v.expr(n, f.field, f.src, env); ok && !TypeText.Accepts(t) {
			v.errorf(n.ID, f.field, "This must be text, but the formula gives %s.", t.label())
		}
	}
	v.fields(n, "fields", n.Fields)
}

func (v *validator) verify(n Node, env *typeScope) {
	target, ok := v.byID[n.Target]
	switch {
	case n.Target == "":
		v.errorf(n.ID, "target", "Choose the write this step checks.")
		return
	case !ok || !target.IsWrite():
		v.errorf(n.ID, "target", "%q is not a write step, so there is nothing to verify.", n.Target)
		return
	case !slices.Contains(v.ancestors[n.ID], n.Target):
		v.errorf(n.ID, "target", "Place this check after %q, the write it verifies.", n.Target)
		return
	}
	for _, key := range sortedKeys(n.Expect) {
		v.expr(n, "expect."+key, n.Expect[key], env)
	}
}

func (v *validator) undo(n Node) {
	target, ok := v.byID[n.Target]
	switch {
	case n.Target == "":
		v.errorf(n.ID, "target", "Choose the write this step takes back.")
	case !ok || !target.IsWrite():
		v.errorf(n.ID, "target", "%q is not a write step, so there is nothing to take back.", n.Target)
	}
	if !v.connector(n, false) {
		return
	}
	switch n.Connector.Operation {
	case "create", "update", "delete", "call":
	default:
		v.errorf(n.ID, "connector.operation", "Choose how to take the write back: create, update, delete, or call.")
	}
	// An undo reads the write it reverses and the write's own inputs.
	env := v.scope(n.Target)
	if outs, ok := v.outputs[n.Target]; ok {
		env.outputs[n.Target] = outs
	}
	v.exprMap(n, "match", n.Match, env, nil)
	v.exprMap(n, "values", n.Values, env, nil)
}

// fields checks declared fields: valid, unique names and known types.
func (v *validator) fields(n Node, field string, fs []Field) {
	seen := map[string]bool{}
	for _, f := range fs {
		switch {
		case !fieldNamePattern.MatchString(f.Name):
			v.errorf(n.ID, field, "The field name %q must start with a letter and use only letters, digits, and underscores.", f.Name)
		case seen[f.Name]:
			v.errorf(n.ID, field, "Two fields are named %q.", f.Name)
		case !f.Type.Valid():
			v.errorf(n.ID, field, "Field %q has no type; choose text, number, yes/no, date, list, record, or any.", f.Name)
		case !f.Role.valid():
			v.errorf(n.ID, field, "Field %q has an unknown role %q.", f.Name, f.Role)
		}
		seen[f.Name] = true
	}
}

// writes applies the publish bar every write must clear: a known way for a
// repeat to stay safe, and a Verify step that checks it landed.
func (v *validator) writes() {
	verified := map[string]bool{}
	for _, n := range v.g.Nodes {
		if n.Type == NodeVerify && n.Target != "" {
			verified[n.Target] = true
		}
	}
	for _, id := range v.order {
		n := v.byID[id]
		if !n.IsWrite() {
			if n.Write != nil {
				v.warnf(n.ID, "write", "This step only reads, so its write settings are ignored.")
			}
			continue
		}
		w := n.Write
		if w == nil {
			w = &WriteSpec{}
		}
		v.writeSpec(n, w)
		if !verified[n.ID] {
			v.errorf(n.ID, "verify", "Add a Verify step that checks this write landed.")
		}
		if tr := v.triggerSpec(); tr != nil && n.Connector != nil && tr.Connector == n.Connector.Connector &&
			tr.Object != "" && tr.Object == n.Connector.Object {
			v.warnf(n.ID, "connector", "This write changes the %s that starts this automation, so it could start itself. Shadway skips changes its own firings made; add a trigger filter if other changes should not fire either.", tr.Object)
		}
	}
}

// trigger_ returns the automation's trigger, if it has one.
func (v *validator) triggerSpec() *TriggerSpec {
	for _, n := range v.g.Nodes {
		if n.Type == NodeTrigger {
			return n.Trigger
		}
	}
	return nil
}

func (v *validator) writeSpec(n Node, w *WriteSpec) {
	switch {
	case w.Idempotency == "" && n.Type == NodeUseWebsite:
		// A website cannot deduplicate on its own; Shadway's claim is the
		// only safe repeat.
	case w.Idempotency == "":
		v.errorf(n.ID, "write.idempotency", "Shadway can't tell how a repeat of this write stays safe, because %s doesn't say. Use a step the app offers.", connectorName(n))
	case !w.Idempotency.valid():
		v.errorf(n.ID, "write.idempotency", "%q is not a repeat strategy.", w.Idempotency)
	case n.Type == NodeUseWebsite && w.Idempotency != IdemStoreClaimed:
		v.errorf(n.ID, "write.idempotency", "A website cannot deduplicate on its own, so a website step uses store_claimed.")
	}
	if w.Key != "" {
		if t, ok := v.expr(n, "write.key", w.Key, v.scope(n.ID)); ok && !TypeText.Accepts(t) {
			v.errorf(n.ID, "write.key", "The repeat key must be text or a number, but this gives %s.", t.label())
		}
	}
	switch w.Effect {
	case "", EffectWrite, EffectIrreversible:
	default:
		v.errorf(n.ID, "write.effect", "A write's effect is write or irreversible.")
	}
	if w.Amount != "" {
		if t, ok := v.expr(n, "write.amount", w.Amount, v.scope(n.ID)); ok && !TypeNumber.Accepts(t) {
			v.errorf(n.ID, "write.amount", "The amount must be a number, but this gives %s.", t.label())
		}
	}
}

func connectorName(n Node) string {
	if n.Connector != nil && n.Connector.Connector != "" {
		return n.Connector.Connector
	}
	return "the app"
}

// stepLabel names a node type the way the builder shows it.
func stepLabel(t NodeType) string {
	return strings.ReplaceAll(string(t), "_", " ")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
