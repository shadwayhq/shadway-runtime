package recipe

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
)

// Kind is what a published recipe is: an action an agent (or another recipe)
// invokes with inputs, or an automation a trigger fires.
type Kind string

// The recipe kinds.
const (
	KindAction     Kind = "action"
	KindAutomation Kind = "automation"
)

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool { return k == KindAction || k == KindAutomation }

// NodeType is the closed set of node kinds the builder offers.
type NodeType string

// The node types. Their behavior at runtime is described on each constant;
// validation enforces the configuration each one needs.
const (
	// NodeTrigger starts an automation: a schedule, a connector webhook or
	// poll, an inbound email or text, or a manual fire. Its fields describe
	// the item that fired it.
	NodeTrigger NodeType = "trigger"
	// NodeInputs starts an action: the typed values the caller passes.
	NodeInputs NodeType = "inputs"
	// NodeLookUp reads records from a connected system.
	NodeLookUp NodeType = "look_up"
	// NodeCreate, NodeUpdate and NodeDelete write a record. Each is one judged,
	// fenced effect.
	NodeCreate NodeType = "create"
	NodeUpdate NodeType = "update"
	NodeDelete NodeType = "delete"
	// NodeCallAPI makes a raw call through a connector. A GET is a read; any
	// other method is a write.
	NodeCallAPI NodeType = "call_api"
	// NodeUseWebsite runs a browser job for a portal with no API.
	NodeUseWebsite NodeType = "use_website"
	// NodeMap computes new values with formulas.
	NodeMap NodeType = "map"
	// NodeIf branches on a yes/no formula.
	NodeIf NodeType = "if"
	// NodeForEach repeats its body once per item of a list.
	NodeForEach NodeType = "for_each"
	// NodeCheck stops the firing when a yes/no formula is false.
	NodeCheck NodeType = "check"
	// NodeWait pauses the firing for a while or until a date.
	NodeWait NodeType = "wait"
	// NodeUseAction runs another published action as a child firing and
	// exposes what it returned. Its own writes are judged inside the child.
	NodeUseAction NodeType = "use_action"
	// NodeVerify reads back what a write did and confirms it landed.
	NodeVerify NodeType = "verify"
	// NodeUndo declares how to take a write back. It is never on the main
	// path; it runs only as compensation.
	NodeUndo NodeType = "undo"
	// NodeOutput names the values the recipe returns.
	NodeOutput NodeType = "output"
)

// nodeTypes is every node type, for validation and documentation.
var nodeTypes = []NodeType{
	NodeTrigger, NodeInputs, NodeLookUp, NodeCreate, NodeUpdate, NodeDelete, NodeCallAPI,
	NodeUseWebsite, NodeMap, NodeIf, NodeForEach, NodeCheck, NodeWait, NodeUseAction,
	NodeVerify, NodeUndo, NodeOutput,
}

// Valid reports whether t is a known node type.
func (t NodeType) Valid() bool { return slices.Contains(nodeTypes, t) }

// Port is the named exit of a node an edge leaves from.
type Port string

// The ports. Every node has "next" except If (then/else) and For-each
// (each/done); an empty port on an edge means "next".
const (
	PortNext Port = "next"
	PortThen Port = "then"
	PortElse Port = "else"
	PortEach Port = "each"
	PortDone Port = "done"
)

// portsFor lists the exits a node type may have.
func portsFor(t NodeType) []Port {
	switch t {
	case NodeIf:
		return []Port{PortThen, PortElse}
	case NodeForEach:
		return []Port{PortEach, PortDone}
	case NodeUndo:
		return nil
	case NodeOutput:
		return nil
	default:
		return []Port{PortNext}
	}
}

// TriggerKind is what fires an automation.
type TriggerKind string

// The trigger kinds.
const (
	TriggerSchedule TriggerKind = "schedule"
	TriggerWebhook  TriggerKind = "webhook"
	TriggerPoll     TriggerKind = "poll"
	TriggerEmail    TriggerKind = "email"
	TriggerSMS      TriggerKind = "sms"
	TriggerManual   TriggerKind = "manual"
)

// Idempotency is how a write is made safe to retry.
type Idempotency string

// The idempotency strategies, the connector manifest's vocabulary. A
// connector step's strategy is the manifest's, stamped at publish; only a
// website step, which no manifest covers, is store_claimed by definition.
const (
	// IdemExternalID sends a key the target system dedupes on.
	IdemExternalID Idempotency = "external_id"
	// IdemLookupBeforeCreate writes a marker derived from the repeat key with
	// the record, and a repeat finds it before creating another.
	IdemLookupBeforeCreate Idempotency = "lookup_before_create"
	// IdemStoreClaimed relies on Shadway's own claim record: a write is
	// dispatched at most once and an unclear outcome is verified, never
	// retried blind.
	IdemStoreClaimed Idempotency = "store_claimed"
	// IdemNatural sets a target state, so repeating it changes nothing.
	IdemNatural Idempotency = "natural"
)

func (i Idempotency) valid() bool {
	switch i {
	case IdemExternalID, IdemLookupBeforeCreate, IdemStoreClaimed, IdemNatural:
		return true
	}
	return false
}

// EffectType is what a step does to the outside world, in the vocabulary
// workspace rules and a job's authority use. It comes from the connector's
// manifest, stamped at publish, never from the graph's author.
type EffectType string

// The effect types, matching connectors.EffectType.
const (
	EffectTypeRead         EffectType = "read"
	EffectTypeCreate       EffectType = "create"
	EffectTypeModify       EffectType = "modify"
	EffectTypeDelete       EffectType = "delete"
	EffectTypeSend         EffectType = "send"
	EffectTypeCommitMoney  EffectType = "commit_money"
	EffectTypeChangeAccess EffectType = "change_access"
	EffectTypeAgree        EffectType = "agree"
)

// Effect classifies a write for the gateway.
type Effect string

// The write effects, matching the runtime's ActionEffect values.
const (
	EffectRead         Effect = "read"
	EffectWrite        Effect = "write"
	EffectIrreversible Effect = "irreversible"
)

// Graph is a recipe: nodes and the edges between their ports. Control flows
// along edges; data flows by reference, each formula naming the upstream node
// whose output it reads ("new_order.total").
type Graph struct {
	Nodes []Node `json:"nodes"`
	Edges []Edge `json:"edges"`
	// Notes are sticky notes on the canvas. Like positions, they are
	// presentation only: excluded from the graph hash and never run.
	Notes []Note `json:"notes,omitempty"`
	// Contract is what the action promises beyond its inputs and results:
	// when it may run and what its changes guarantee. See ContractOf.
	Contract *ContractSpec `json:"contract,omitempty"`
}

// Note is a sticky note a person leaves on the canvas.
type Note struct {
	ID       string    `json:"id"`
	Text     string    `json:"text"`
	Position *Position `json:"position,omitempty"`
}

// Edge connects one node's exit port to the next node.
type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Port Port   `json:"port,omitempty"`
}

// port returns the edge's port with the default applied.
func (e Edge) port() Port {
	if e.Port == "" {
		return PortNext
	}
	return e.Port
}

// Position is where a node sits on the canvas. It is presentation only and is
// excluded from the graph hash, so moving a node never cuts a new revision.
type Position struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Node is one step. Which of the optional sections apply depends on Type;
// validation reports a missing section in plain language.
type Node struct {
	ID       string    `json:"id"`
	Type     NodeType  `json:"type"`
	Title    string    `json:"title,omitempty"`
	Position *Position `json:"position,omitempty"`
	// UI keeps the editor's own wording for the step's settings ("over 500",
	// "2 days"). It is presentation only: never run and left out of the hash.
	UI map[string]string `json:"ui,omitempty"`

	// Trigger configures a trigger node.
	Trigger *TriggerSpec `json:"trigger,omitempty"`
	// Fields declares the typed values the node produces: action inputs,
	// trigger item columns, look-up record fields, agent results, or the
	// answers a person gives.
	Fields []Field `json:"fields,omitempty"`
	// Connector names the connected system and object a connector node uses.
	Connector *ConnectorSpec `json:"connector,omitempty"`
	// Values maps a target field (or output name) to the formula that fills
	// it: record values for a write, new values for Map, returned values for
	// Output.
	Values map[string]string `json:"values,omitempty"`
	// Match maps a field to the formula identifying the record(s) a look-up,
	// update or delete targets.
	Match map[string]string `json:"match,omitempty"`
	// Write is the safety answer every write carries.
	Write *WriteSpec `json:"write,omitempty"`
	// Condition is the yes/no formula an If or Check tests.
	Condition string `json:"condition,omitempty"`
	// Message is the plain-language text a Check stops with, or the question
	// Ask-a-person asks.
	Message string `json:"message,omitempty"`
	// Items is the list formula a For-each walks; MaxItems caps it.
	Items    string `json:"items,omitempty"`
	MaxItems int    `json:"max_items,omitempty"`
	// Wait configures a Wait node.
	Wait *WaitSpec `json:"wait,omitempty"`
	// Action names the published action a Use-action step runs. Values are
	// the inputs it passes.
	Action string `json:"action,omitempty"`
	// ActionContract is the contract version of Action the step was
	// published against. Publish fills it in when it is empty; the step runs
	// the newest implementation of that contract, so a new contract of the
	// action it uses never changes what this action does.
	ActionContract int32 `json:"action_contract,omitempty"`
	// Website configures a Use-a-website node.
	Website *WebsiteSpec `json:"website,omitempty"`
	// Target is the write a Verify or Undo node concerns.
	Target string `json:"target,omitempty"`
	// Expect maps an observed field to the formula giving its expected value,
	// for a Verify node.
	Expect map[string]string `json:"expect,omitempty"`
}

// TriggerSpec configures what fires an automation.
type TriggerSpec struct {
	Kind TriggerKind `json:"kind"`
	// Connector, Connection, Object and Event name the source for a webhook
	// or poll trigger ("microsoft_excel", conn id, "rows", "created").
	Connector  string `json:"connector,omitempty"`
	Connection string `json:"connection,omitempty"`
	Object     string `json:"object,omitempty"`
	Event      string `json:"event,omitempty"`
	// Schedule configures a schedule trigger.
	Schedule *ScheduleSpec `json:"schedule,omitempty"`
	// PollMinutes is how often a poll trigger (and the backstop poll of a
	// webhook trigger) checks for new items.
	PollMinutes int `json:"poll_minutes,omitempty"`
	// ItemID names the item field that identifies the source item, the key a
	// firing is deduplicated on. Empty uses the event's own id.
	ItemID string `json:"item_id,omitempty"`
	// Filter is an optional yes/no formula over the item; an item it rejects
	// never fires.
	Filter string `json:"filter,omitempty"`
}

// ScheduleSpec is when a schedule trigger fires: every N minutes, or at a
// daily time of day (HH:MM, in Timezone) on the listed weekdays (0 = Sunday;
// empty = every day).
type ScheduleSpec struct {
	EveryMinutes int    `json:"every_minutes,omitempty"`
	At           string `json:"at,omitempty"`
	Weekdays     []int  `json:"weekdays,omitempty"`
	Timezone     string `json:"timezone,omitempty"`
}

// ConnectorSpec names the connected system a node talks to.
type ConnectorSpec struct {
	// Connector is the connector id ("google_sheets").
	Connector string `json:"connector"`
	// Connection is the workspace connection to use. Empty means the one the
	// automation is turned on with.
	Connection string `json:"connection,omitempty"`
	// Object is the object type ("row", "file", "message").
	Object string `json:"object,omitempty"`
	// Operation is the manifest operation a Call-API node performs
	// ("share", "free_busy"), or the compensating operation an Undo node
	// performs (create, update, delete, or call).
	Operation string `json:"operation,omitempty"`
	// EffectType is what the step does, stamped from the manifest at publish
	// (see Stamp). A value the graph's author wrote is overwritten.
	EffectType EffectType `json:"effect_type,omitempty"`
}

// WriteSpec is what a write needs beyond its values. Whether it runs on its
// own or asks first is not here: workspace rules decide that when the write
// happens.
type WriteSpec struct {
	// Idempotency is how a repeat of the write stays safe. For a connector
	// step it is stamped from the manifest at publish.
	Idempotency Idempotency `json:"idempotency,omitempty"`
	// Key is a formula giving the business key that makes two firings the
	// same write ("inputs.contract_id"). Set, a job that runs the action
	// again for the same contract repeats the first write instead of making a
	// second one. Empty, the write is only safe to repeat within one firing.
	Key string `json:"key,omitempty"`
	// Effect is write (correctable) or irreversible. Empty means write. It
	// can only make a step stricter than its effect type implies.
	Effect Effect `json:"effect,omitempty"`
	// Amount is a formula for money the write moves, in minor units. Set, the
	// write is spend-bearing and reserves mandate spend.
	Amount string `json:"amount,omitempty"`
}

// WaitSpec is how long a Wait node pauses: a fixed number of minutes or until
// the date a formula gives.
type WaitSpec struct {
	Minutes int    `json:"minutes,omitempty"`
	Until   string `json:"until,omitempty"`
}

// WebsiteSpec configures a Use-a-website node.
type WebsiteSpec struct {
	StartURL  string `json:"start_url"`
	Objective string `json:"objective"`
	// ReadOnly declares the job only looks. A website job that may change
	// something is a write and needs the write safety answer.
	ReadOnly bool `json:"read_only,omitempty"`
}

// Limits on a graph's size.
const (
	// MaxNodes caps the nodes in one graph.
	MaxNodes = 200
	// MaxEdges caps the edges in one graph.
	MaxEdges = 400
	// MaxGraphBytes caps the encoded graph.
	MaxGraphBytes = 1 << 20
	// MaxNotes caps the sticky notes on one canvas.
	MaxNotes = 100
	// MaxUIEntries caps the editor wording one step keeps.
	MaxUIEntries = 32
	// MaxForEachItems is the hard ceiling on one For-each's fan-out.
	MaxForEachItems = 1000
	// DefaultForEachItems applies when a For-each sets no cap.
	DefaultForEachItems = 100
)

// Parse decodes a graph strictly: unknown fields are rejected so a typo in a
// section name surfaces instead of silently dropping configuration.
func Parse(raw []byte) (Graph, error) {
	if len(raw) > MaxGraphBytes {
		return Graph{}, fmt.Errorf("recipe: graph is larger than %d bytes", MaxGraphBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var g Graph
	if err := dec.Decode(&g); err != nil {
		return Graph{}, fmt.Errorf("recipe: decode graph: %w", err)
	}
	if dec.More() {
		return Graph{}, fmt.Errorf("recipe: decode graph: trailing data")
	}
	return g, nil
}

// Hash is the SHA-256 (hex) of the graph's canonical form: nodes sorted by id,
// edges by (from, port, to), default ports spelled out, and canvas positions,
// titles, editor wording and notes dropped. Two graphs that behave identically hash identically, so
// a revision is cut only when behavior changes.
func Hash(g Graph) (string, error) {
	// Notes are left out with positions and titles.
	canon := Graph{
		Nodes: make([]Node, len(g.Nodes)),
		Edges: make([]Edge, len(g.Edges)),
	}
	for i, n := range g.Nodes {
		n.Position = nil
		n.Title = ""
		n.UI = nil
		canon.Nodes[i] = n
	}
	for i, e := range g.Edges {
		e.Port = e.port()
		canon.Edges[i] = e
	}
	slices.SortFunc(canon.Nodes, func(a, b Node) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(canon.Edges, func(a, b Edge) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.Port, b.Port), cmp.Compare(a.To, b.To))
	})
	raw, err := json.Marshal(canon)
	if err != nil {
		return "", fmt.Errorf("recipe: encode graph: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Node returns the node with the given id.
func (g Graph) Node(id string) (Node, bool) {
	for _, n := range g.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return Node{}, false
}

// Entry returns the node a firing starts at: the trigger of an automation or
// the inputs of an action.
func (g Graph) Entry() (Node, bool) {
	for _, n := range g.Nodes {
		if n.Type == NodeTrigger || n.Type == NodeInputs {
			return n, true
		}
	}
	return Node{}, false
}

// Next returns the node an exit port leads to, if any.
func (g Graph) Next(from string, port Port) (string, bool) {
	for _, e := range g.Edges {
		if e.From == from && e.port() == port {
			return e.To, true
		}
	}
	return "", false
}

// IsWrite reports whether the node changes the outside world, and so must
// carry the write safety answer and be judged as its own effect.
func (n Node) IsWrite() bool {
	switch n.Type {
	case NodeCreate, NodeUpdate, NodeDelete:
		return true
	case NodeCallAPI:
		// An unstamped call is treated as a write: only the manifest can say
		// an operation only reads.
		return n.Connector == nil || n.Connector.EffectType != EffectTypeRead
	case NodeUseWebsite:
		return n.Website == nil || !n.Website.ReadOnly
	default:
		return false
	}
}

// WriteEffect is the gateway effect class of a write node.
func (n Node) WriteEffect() Effect {
	if !n.IsWrite() {
		return EffectRead
	}
	if n.Write != nil && n.Write.Effect == EffectIrreversible {
		return EffectIrreversible
	}
	if n.Type == NodeDelete && (n.Write == nil || n.Write.Effect == "") {
		return EffectIrreversible
	}
	return EffectWrite
}

// Effect returns what the step does to the outside world: the stamped
// effect type of a connector step, modify for a website step that may change
// something, and read for everything else. A Use-action step's changes are
// its child's, reported by that action's own contract.
func (n Node) Effect() EffectType {
	switch {
	case n.Connector != nil && n.Connector.EffectType != "" && n.Type != NodeUndo:
		return n.Connector.EffectType
	case n.Type == NodeUseWebsite && n.IsWrite():
		return EffectTypeModify
	case n.IsWrite():
		return ""
	default:
		return EffectTypeRead
	}
}

// OperationFacts is what a connector's manifest says about one operation.
type OperationFacts struct {
	// Effect is what the operation does.
	Effect EffectType
	// Strategy is how a repeat of it stays safe.
	Strategy Idempotency
	// Location names the parameters that say where a record lives or which
	// record is targeted, rather than what the record says.
	Location map[string]bool
	// Recipients names the parameters that reach people.
	Recipients map[string]bool
	// EventStart, EventZone and Calendar name the parameters holding when an
	// event starts, the zone of a start without an offset, and its calendar.
	// Empty for an operation on anything but events.
	EventStart string
	EventZone  string
	Calendar   string
	// Returns is what the object's records carry, by field name, so later
	// steps may read what a look-up found (its first record) or what a
	// create or update left; Open is set for an object whose fields come from
	// the account (a sheet's columns), where any name may be read.
	Returns map[string]FieldType
	Open    bool
	// Takes is what the operation accepts, by parameter name, so a value of
	// the wrong kind (an id where a list of files goes) is refused at
	// publish rather than failing at run.
	Takes map[string]FieldType
	// Files names the parameters that take files; ContentSwitch is the
	// look-up parameter that makes its records carry file content.
	Files         map[string]bool
	ContentSwitch string
}

// ConnectorFacts is what the compiler reads from connector manifests to
// stamp a graph and derive its contract. ok is false for an operation the
// manifest does not offer.
type ConnectorFacts func(connector, object, op, operation string) (facts OperationFacts, ok bool)

// Stamp writes the manifest's facts into every connector step: the effect
// type of what it does and, for a write, the idempotency strategy. It runs at
// publish, before validation and hashing, so a graph's author can never
// declare a step's effect, and a change to a manifest shows as a change to
// the graph. Steps whose operation the manifest does not offer are left
// unstamped for validation to report.
func Stamp(g *Graph, facts ConnectorFacts) {
	if facts == nil {
		return
	}
	for i := range g.Nodes {
		n := &g.Nodes[i]
		if n.Connector == nil || n.Type == NodeUndo {
			continue
		}
		op, operation := connectorOp(*n)
		if op == "" {
			continue
		}
		spec := *n.Connector
		spec.EffectType = ""
		f, ok := facts(spec.Connector, spec.Object, op, operation)
		if ok {
			spec.EffectType = f.Effect
		}
		n.Connector = &spec
		if ok && n.IsWrite() {
			w := WriteSpec{}
			if n.Write != nil {
				w = *n.Write
			}
			w.Idempotency = f.Strategy
			n.Write = &w
		}
	}
}

// connectorOp is the connector operation a step performs, and for a call the
// manifest operation's name.
func connectorOp(n Node) (op, operation string) {
	switch n.Type {
	case NodeLookUp:
		return OpLookup, ""
	case NodeCreate:
		return OpCreate, ""
	case NodeUpdate:
		return OpUpdate, ""
	case NodeDelete:
		return OpDelete, ""
	case NodeCallAPI:
		return OpCall, n.Connector.Operation
	}
	return "", ""
}
