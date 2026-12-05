package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// The work plan is the runtime-owned answer to "where does this task stand".
// A long task used to reconstruct that every wake from a transcript window and
// a 400-character note the model wrote to itself; once the window slid past an
// early bounce, the model tried the bounced address again. Here the runtime
// keeps the plan, every attempt, and the progress counters as typed state, and
// the model only PROPOSES changes (update_plan) that the runtime validates.
//
// Three rules carry the trust boundary:
//   - Only runtime-measured outcomes move an item to done. The model cites
//     evidence; the runtime decides whether that evidence is strong enough and
//     belongs to the item.
//   - A transport "ok" is not an effect. An email that sent is evidence that it
//     sent, not that the thing it asked for happened.
//   - Failed attempts never age out, so the model is never asked to remember a
//     dead end on its own.

// Plan and attempt bounds. They keep the working set a compact view, never a
// second transcript: a plan with forty items is already a case to split.
const (
	maxWorkItems       = 40
	maxAttempts        = 200
	maxItemSummaryRune = 600
	maxAttemptErrRunes = 300
	maxNoticeCount     = 12
	// maxNoteRunes bounds the model's private working note.
	maxNoteRunes = 400
)

// WorkStatus is a work item's lifecycle. The runtime additionally derives
// "waiting" for display (an open wait hangs off one of the item's attempts);
// it is never stored, so it can never go stale.
type WorkStatus string

const (
	WorkPending WorkStatus = "pending"
	WorkActive  WorkStatus = "active"
	WorkBlocked WorkStatus = "blocked"
	WorkDone    WorkStatus = "done"
	WorkDropped WorkStatus = "dropped"
)

// Closure is how strongly a done item's evidence establishes it. The runtime
// computes it; the model never writes it.
type Closure string

const (
	// ClosureVerified: the item's structured criteria hold on verified facts.
	ClosureVerified Closure = "verified"
	// ClosureConfirmed: evidence that is both strong (a confirmed effect, a
	// verified fact, a satisfied wait, the person's input, a read) and linked
	// to this item's own attempts.
	ClosureConfirmed Closure = "confirmed"
	// ClosureUnconfirmed: the only evidence is a write whose transport said ok.
	// Recorded, but the finish check treats the item as still open.
	ClosureUnconfirmed Closure = "unconfirmed"
)

// WorkPlan is the task's decomposition into items. Items are append-only (a
// dropped item stays, with its reason) so every closure stays auditable.
type WorkPlan struct {
	Items    []WorkItem `json:"items,omitempty"`
	ActiveID string     `json:"active_id,omitempty"`
	// Seq is the last minted item number; ids are wi_<n>, stable for the run.
	Seq int `json:"seq,omitempty"`
}

// WorkItem is one piece of the task: "collect the I-9", "get the invoice
// reissued with the PO". DoneWhen is free text for the model; Criteria, when
// set, is machine-checked with the same machinery as the mandate's success
// criteria.
type WorkItem struct {
	ID         string               `json:"id"`
	Title      string               `json:"title"`
	DoneWhen   string               `json:"done_when,omitempty"`
	Criteria   []shadway.Constraint `json:"criteria,omitempty"`
	Status     WorkStatus           `json:"status"`
	Closure    Closure              `json:"closure,omitempty"`
	DependsOn  []string             `json:"depends_on,omitempty"`
	BlockedOn  string               `json:"blocked_on,omitempty"`
	Evidence   []string             `json:"evidence,omitempty"`
	Summary    string               `json:"summary,omitempty"`
	DropReason string               `json:"drop_reason,omitempty"`
	OpenedWake int                  `json:"opened_wake"`
	OpenedAt   time.Time            `json:"opened_at,omitzero"`
	// StartedWake is when the item last became active: where its recent steps
	// begin in the prompt.
	StartedWake int `json:"started_wake,omitempty"`
	ClosedWake  int `json:"closed_wake,omitempty"`
}

// AttemptTransport is what the gateway and channel said about one attempt.
type AttemptTransport string

const (
	TransportOK       AttemptTransport = "ok"
	TransportFailed   AttemptTransport = "failed"
	TransportDenied   AttemptTransport = "denied"
	TransportDeclined AttemptTransport = "declined" // a human declined, or never answered, an approval
)

// EffectOutcome is reconciliation's judgment of what actually happened in the
// world. Empty means the attempt was never reconciled.
type EffectOutcome string

const (
	EffectConfirmed EffectOutcome = "confirmed"
	EffectRefuted   EffectOutcome = "refuted"
	EffectUnknown   EffectOutcome = "unknown"
)

// retryPolicyDenial classifies a structural authority denial with no retry
// window (matched_deny, no_matching_allow). It is permanent for the mandate
// version it was decided against, and only for that version: an amendment can
// grant what the old version refused.
const retryPolicyDenial shadway.RecoveryCondition = "policy_denial"

// Attempt is one action the task tried, kept separately from the transcript so
// it never ages out. Transport and Effect are deliberately separate: the
// transport said what the channel returned, reconciliation says what the world
// did. Reconciliation fills Effect and never overwrites Transport.
type Attempt struct {
	// ID is the short handle the model cites as evidence ("a12").
	ID          string `json:"id"`
	ItemID      string `json:"item_id,omitempty"`
	Action      string `json:"action"`
	Fingerprint string `json:"fingerprint"`
	// Target is a short rendering of the identity params ("to=ap@acme.com"),
	// so the working set can say what was tried without replaying params.
	Target string `json:"target,omitempty"`
	Read   bool   `json:"read,omitempty"`

	ExecutionEventID string           `json:"execution_event_id"`
	Transport        AttemptTransport `json:"transport"`

	ReconciliationEventID string        `json:"reconciliation_event_id,omitempty"`
	Effect                EffectOutcome `json:"effect,omitempty"`

	Error          string                    `json:"error,omitempty"`
	RetryClass     shadway.RecoveryCondition `json:"retry_class,omitempty"`
	MandateVersion int                       `json:"mandate_version,omitempty"`

	Wake     int `json:"wake"`
	LastWake int `json:"last_wake,omitempty"`
	Count    int `json:"count"`

	// OperationID, ResultWake, and EvidenceRefs are set when an operation the
	// attempt started finishes: which operation, the wake its result arrived
	// on, and the runtime-recorded evidence of what it did. They outlive the
	// operation's snapshot, which is dropped once it is terminal, so the result
	// stays citable on later wakes.
	OperationID  string   `json:"operation_id,omitempty"`
	ResultWake   int      `json:"result_wake,omitempty"`
	EvidenceRefs []string `json:"evidence_refs,omitempty"`
}

// blocksRepeat reports whether this attempt proves a repeat can never succeed.
// Only failures that are about the attempt itself qualify; a temporary denial
// clears with time (and the loop already waits it out), an approval decline is
// a human's call to revisit, and an indeterminate or unknown outcome needs
// reconciling, not refusing.
func (at Attempt) blocksRepeat(mandateVersion int) bool {
	switch at.RetryClass {
	case shadway.RecoveryDefinitiveFailure, shadway.RecoveryVerificationRefute, shadway.RecoverySecurityViolation:
		return true
	case retryPolicyDenial:
		return at.MandateVersion == mandateVersion
	default:
		return false
	}
}

// failed reports whether the attempt belongs on the "do not repeat" list.
func (at Attempt) failed() bool {
	return at.Transport == TransportFailed || at.Transport == TransportDenied || at.Effect == EffectRefuted
}

// Progress holds the stall governor's counters and the runtime's notices for
// the next wake. Notices are how a refused closure, a blocked repeat, or a
// stall warning reaches the model: once, on the very next prompt.
type Progress struct {
	Digest           string   `json:"digest,omitempty"`
	StallWakes       int      `json:"stall_wakes,omitempty"`
	LastProgressWake int      `json:"last_progress_wake,omitempty"`
	RejectedFinishes int      `json:"rejected_finishes,omitempty"`
	Notices          []string `json:"notices,omitempty"`
}

func (p *Progress) notice(format string, args ...any) {
	if len(p.Notices) >= maxNoticeCount {
		return
	}
	p.Notices = append(p.Notices, fmt.Sprintf(format, args...))
}

// PlanUpdate is the model's proposed change to the work plan, parsed from its
// update_plan call. Every part is a request the runtime validates; nothing here
// is applied on the model's say-so alone.
type PlanUpdate struct {
	Add         []PlanItemSpec       `json:"add,omitempty"`
	Active      string               `json:"active,omitempty"`
	Close       []PlanClose          `json:"close,omitempty"`
	Block       []PlanBlock          `json:"block,omitempty"`
	Unblock     []string             `json:"unblock,omitempty"`
	Commitments []CommitmentProposal `json:"commitments,omitempty"`
	Settle      []CommitmentSettle   `json:"settle,omitempty"`
	// Notes is the model's private working note, the successor to the note
	// tool. It is shown back to the model next wake and to nobody else.
	Notes string `json:"notes,omitempty"`
	// ParseError is set by the planner when the model's update_plan call could
	// not be decoded; the runtime reports it instead of applying anything.
	ParseError string `json:"parse_error,omitempty"`
}

// PlanItemSpec proposes one new item.
type PlanItemSpec struct {
	Title     string               `json:"title"`
	DoneWhen  string               `json:"done_when,omitempty"`
	Criteria  []shadway.Constraint `json:"criteria,omitempty"`
	DependsOn []string             `json:"depends_on,omitempty"`
}

// PlanClose proposes closing an item as done (with evidence) or dropped (with
// a reason).
type PlanClose struct {
	ID       string     `json:"id"`
	Status   WorkStatus `json:"status"`
	Summary  string     `json:"summary,omitempty"`
	Evidence []string   `json:"evidence,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}

// MetaOpenSteps is the prompt meta key carrying the open steps, as JSON
// [OpenStep]s, for the planner to require in finish.
const MetaOpenSteps = "open_steps"

// OpenStep is one step a finish must give a result.
type OpenStep struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// OpenSteps lists the steps a finish has yet to give a result.
func OpenSteps(p WorkPlan) []OpenStep {
	var out []OpenStep
	for _, it := range p.Items {
		if it.Status != WorkDone && it.Status != WorkDropped {
			out = append(out, OpenStep{ID: it.ID, Title: it.Title})
		}
	}
	return out
}

// openItemIDs lists the items a finish has yet to give a result: everything
// not done or dropped.
func openItemIDs(p WorkPlan) []string {
	var open []string
	for _, it := range p.Items {
		if it.Status != WorkDone && it.Status != WorkDropped {
			open = append(open, it.ID)
		}
	}
	return open
}

// PlanBlock marks an item blocked on something outside the task's control.
type PlanBlock struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// CommitmentProposal records a promise the model read or made. It must cite
// the event it came from; the runtime stamps provenance from that event, so a
// promise that arrived in an outside party's message stays marked unverified.
type CommitmentProposal struct {
	Party       string              `json:"party"`
	Direction   CommitmentDirection `json:"direction"`
	Description string              `json:"description"`
	Due         string              `json:"due,omitempty"`
	SourceEvent string              `json:"source_event"`
}

// CommitmentSettle moves a recorded commitment to a terminal status.
type CommitmentSettle struct {
	ID       string           `json:"id"`
	Status   CommitmentStatus `json:"status"`
	Evidence string           `json:"evidence,omitempty"`
}

// Fingerprint identifies an action as a logical attempt. With no repeat
// identity the full canonical params count, so two actions that differ in any
// param never collide; with one, only the named params count, compared case-
// and space-insensitively (addresses, thread ids). encoding/json sorts map
// keys, so the encoding is canonical and replay-stable.
func Fingerprint(action shadway.Action) string {
	subject := action.Params
	if len(action.RepeatIdentity) > 0 {
		subject = make(map[string]any, len(action.RepeatIdentity))
		for _, key := range action.RepeatIdentity {
			subject[key] = normalizeIdentity(action.Params[key])
		}
	}
	raw, err := json.Marshal(subject)
	if err != nil {
		raw = []byte(fmt.Sprint(subject))
	}
	sum := sha256.Sum256(append([]byte(action.Name+"\x1f"), raw...))
	return hex.EncodeToString(sum[:8])
}

// exactDigest identifies an action by its name and all of its params, as
// given. json.Marshal sorts map keys, so the same params always hash the same.
func exactDigest(action shadway.Action) string {
	raw, err := json.Marshal(action.Params)
	if err != nil {
		raw = []byte(fmt.Sprint(action.Params))
	}
	sum := sha256.Sum256(append([]byte(action.Name+"\x1f"), raw...))
	return hex.EncodeToString(sum[:8])
}

func normalizeIdentity(v any) any {
	switch t := v.(type) {
	case string:
		return strings.ToLower(strings.TrimSpace(t))
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			out = append(out, fmt.Sprint(normalizeIdentity(e)))
		}
		slices.Sort(out)
		return out
	case []string:
		out := make([]string, 0, len(t))
		for _, e := range t {
			out = append(out, strings.ToLower(strings.TrimSpace(e)))
		}
		slices.Sort(out)
		return out
	default:
		return v
	}
}

// attemptTarget renders the params that identify an attempt, short enough for
// a one-line "do not repeat" entry. Without a repeat identity it names the
// action's recipient-like params when present, and nothing otherwise.
func attemptTarget(action shadway.Action) string {
	keys := action.RepeatIdentity
	if len(keys) == 0 {
		for _, k := range []string{"to", "thread_id", "phone_number", "url", "invoice_id", "order_id", "email"} {
			if _, ok := action.Params[k]; ok {
				keys = append(keys, k)
			}
		}
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v, ok := action.Params[k]
		if !ok {
			continue
		}
		parts = append(parts, k+"="+clipString(compactValue(v), 80))
	}
	return strings.Join(parts, " ")
}

func compactValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			out = append(out, fmt.Sprint(e))
		}
		return strings.Join(out, ",")
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(raw)
	}
}

func (p *WorkPlan) item(id string) (int, bool) {
	for i := range p.Items {
		if p.Items[i].ID == id {
			return i, true
		}
	}
	return -1, false
}

func (p *WorkPlan) terminal(id string) bool {
	i, ok := p.item(id)
	return ok && (p.Items[i].Status == WorkDone || p.Items[i].Status == WorkDropped)
}

// activate makes id the active item as of wake, returning the previous active
// item to pending. Blocked and closed items keep their status.
func (p *WorkPlan) activate(id string, wake int) {
	if p.ActiveID == id {
		return
	}
	if i, ok := p.item(p.ActiveID); ok && p.Items[i].Status == WorkActive {
		p.Items[i].Status = WorkPending
	}
	p.ActiveID = id
	if i, ok := p.item(id); ok && (p.Items[i].Status == WorkPending || p.Items[i].Status == WorkBlocked) {
		p.Items[i].Status = WorkActive
		p.Items[i].BlockedOn = ""
		p.Items[i].StartedWake = wake
	}
}

// advance picks the next item to work on once the active one closes: the first
// pending item whose dependencies are all closed. None leaves no active item.
func (p *WorkPlan) advance(wake int) {
	p.ActiveID = ""
	for i := range p.Items {
		it := p.Items[i]
		if it.Status != WorkPending {
			continue
		}
		ready := true
		for _, dep := range it.DependsOn {
			if !p.terminal(dep) {
				ready = false
				break
			}
		}
		if ready {
			p.activate(it.ID, wake)
			return
		}
	}
}

// planShape is the plan's structure: its items, their state, and which one is
// active. Notes and wording are left out, so rewording the plan is not a move.
func planShape(p WorkPlan) string {
	var b strings.Builder
	b.WriteString(p.ActiveID)
	for _, it := range p.Items {
		fmt.Fprintf(&b, "|%s:%s:%s:%s", it.ID, it.Status, it.Closure, it.BlockedOn)
	}
	return b.String()
}

// applyPlanUpdate validates the model's plan change and applies what passes.
// Everything it refuses becomes a notice the model reads on its next wake. It
// is a pure function of state and its arguments, so it runs in the workflow
// body.
func applyPlanUpdate(st *State, upd PlanUpdate, wake int, now time.Time) {
	plan := &st.Plan
	if upd.ParseError != "" {
		st.Progress.notice("update_plan was not applied: its arguments did not parse (%s)", clipRunes(upd.ParseError, 160))
		return
	}
	if notes := strings.TrimSpace(upd.Notes); notes != "" {
		st.Working.Plan = clipRunes(notes, maxNoteRunes)
	}

	for _, spec := range upd.Add {
		title := strings.TrimSpace(spec.Title)
		if title == "" {
			st.Progress.notice("update_plan: an item needs a title; it was not added")
			continue
		}
		if len(plan.Items) >= maxWorkItems {
			st.Progress.notice("update_plan: the plan is at its %d-item limit; %q was not added", maxWorkItems, title)
			continue
		}
		plan.Seq++
		it := WorkItem{
			ID:         "wi_" + strconv.Itoa(plan.Seq),
			Title:      clipRunes(title, 200),
			DoneWhen:   clipRunes(strings.TrimSpace(spec.DoneWhen), 400),
			Criteria:   spec.Criteria,
			Status:     WorkPending,
			OpenedWake: wake,
			OpenedAt:   now,
		}
		for _, dep := range spec.DependsOn {
			if _, ok := plan.item(dep); ok {
				it.DependsOn = append(it.DependsOn, dep)
			} else {
				st.Progress.notice("update_plan: %s depends on unknown item %q; that dependency was ignored", it.ID, dep)
			}
		}
		plan.Items = append(plan.Items, it)
	}

	for _, blk := range upd.Block {
		i, ok := plan.item(blk.ID)
		if !ok || plan.terminal(blk.ID) {
			st.Progress.notice("update_plan: cannot block %q: no such open item", blk.ID)
			continue
		}
		plan.Items[i].Status = WorkBlocked
		plan.Items[i].BlockedOn = clipRunes(strings.TrimSpace(blk.Reason), 200)
		if plan.ActiveID == blk.ID {
			plan.ActiveID = ""
		}
	}
	for _, id := range upd.Unblock {
		i, ok := plan.item(id)
		if !ok || plan.Items[i].Status != WorkBlocked {
			continue
		}
		plan.Items[i].Status = WorkPending
		plan.Items[i].BlockedOn = ""
	}

	for _, c := range upd.Close {
		closeItem(st, c, wake)
	}

	if upd.Active != "" {
		switch {
		case !hasItem(plan, upd.Active):
			st.Progress.notice("update_plan: cannot make %q active: no such item", upd.Active)
		case plan.terminal(upd.Active):
			st.Progress.notice("update_plan: %s is already closed; pick an open item", upd.Active)
		default:
			plan.activate(upd.Active, wake)
		}
	}
	if plan.ActiveID == "" || plan.terminal(plan.ActiveID) {
		plan.advance(wake)
	}

	for _, cp := range upd.Commitments {
		recordCommitment(st, cp, now)
	}
	for _, s := range upd.Settle {
		settleCommitment(st, s, now)
	}
}

func hasItem(p *WorkPlan, id string) bool {
	_, ok := p.item(id)
	return ok
}

func closeItem(st *State, c PlanClose, wake int) {
	plan := &st.Plan
	i, ok := plan.item(c.ID)
	if !ok {
		st.Progress.notice("close %q refused: no such item", c.ID)
		return
	}
	it := &plan.Items[i]
	if it.Status == WorkDone && it.Closure != ClosureUnconfirmed || it.Status == WorkDropped {
		return
	}
	summary := clipRunes(strings.TrimSpace(c.Summary), maxItemSummaryRune)
	switch c.Status {
	case WorkDropped:
		reason := strings.TrimSpace(c.Reason)
		if reason == "" {
			st.Progress.notice("drop %s refused: say why it no longer needs doing", it.ID)
			return
		}
		it.Status, it.DropReason, it.Summary, it.ClosedWake = WorkDropped, clipRunes(reason, 300), summary, wake
	case WorkDone:
		closure, why := computeClosure(*st, *it, c.Evidence)
		if closure == "" {
			st.Progress.notice("close %s refused: %s", it.ID, why)
			return
		}
		it.Status, it.Closure, it.Evidence, it.Summary, it.ClosedWake = WorkDone, closure, slices.Clone(c.Evidence), summary, wake
		if closure == ClosureUnconfirmed {
			st.Progress.notice("%s recorded as done but unconfirmed: %s. If a tool can read the effect back, do that; if not, leave it, and the runtime will ask the person to confirm it when you finish", it.ID, why)
		}
	default:
		st.Progress.notice("close %s refused: status must be done or dropped", it.ID)
		return
	}
	if plan.ActiveID == it.ID {
		plan.ActiveID = ""
	}
}

// evidenceStrength grades one cited reference for one item.
type evidenceStrength int

const (
	evidenceNone evidenceStrength = iota
	evidenceWeak                  // a write whose transport said ok, nothing more
	evidenceStrong
	evidenceRefuting // reconciliation found the effect did not happen
)

// computeClosure decides whether the cited evidence closes the item, and how
// strongly. It returns the empty closure and a reason when it does not.
//
// Structured criteria win outright: when the item declares them, only the
// verified world can close it, whatever is cited. Otherwise evidence must be
// strong AND linked. Strong is something the runtime measured about the world:
// a confirmed effect, a verified fact, a satisfied wait, the person's input, or
// a read (for a read, the observation is the effect). Linked means it came from
// this item's own attempts, or arrived while the item was being worked, so an
// email sent for one item cannot close a different one.
func computeClosure(st State, it WorkItem, evidence []string) (Closure, string) {
	if len(it.Criteria) > 0 {
		if unmet := checkSuccess(it.Criteria, st.World); len(unmet) > 0 {
			return "", "its criteria are unmet: " + describeDiscrepancies(unmet)
		}
		return ClosureVerified, ""
	}
	if len(evidence) == 0 {
		return "", "cite evidence (an attempt id like a3, the step that reported the result like e12, a fact key like fact:invoice.status, or a wait id)"
	}
	best := evidenceNone
	var unknown []string
	for _, ref := range evidence {
		s := gradeEvidence(st, it, ref)
		switch {
		case s == evidenceRefuting:
			return "", fmt.Sprintf("%s shows the effect did NOT happen", ref)
		case s == evidenceNone:
			unknown = append(unknown, ref)
		case s > best:
			best = s
		}
	}
	switch best {
	case evidenceStrong:
		return ClosureConfirmed, ""
	case evidenceWeak:
		return ClosureUnconfirmed, "the only evidence is a write the channel accepted, not its effect"
	default:
		return "", fmt.Sprintf("no cited evidence belongs to %s or shows its outcome (%s)", it.ID, strings.Join(unknown, ", "))
	}
}

// inWindow reports whether an observation can speak for an item: it was made
// under the item, or while the item was open. One observation often settles
// several items (a call that asks two questions, a reply that answers three,
// a browser run that reads back a confirmation), so it is not limited to the
// item that happened to be active. It can never predate the item. A write's
// own effect is different: it belongs to the item it was made for, so
// gradeEvidence never lets one carry over.
func inWindow(it WorkItem, at Attempt) bool {
	// An operation's observation arrives when it finishes, not when it was
	// started: a run started before the plan existed still reports during it.
	return at.ItemID == it.ID || at.Wake >= it.OpenedWake || at.ResultWake >= it.OpenedWake && at.ResultWake > 0
}

func gradeEvidence(st State, it WorkItem, ref string) evidenceStrength {
	ref = strings.TrimSpace(ref)
	if at, ok := attemptByRef(st, ref); ok {
		return gradeAttempt(it, at)
	}
	if at, ok := attemptByResult(st, ref); ok {
		// A finished operation, or one piece of its evidence, cited directly:
		// it speaks for the attempt that started it.
		return gradeAttempt(it, at)
	}
	if at, ok := attemptByStep(st, ref); ok {
		// A recent-steps handle (e4): the prompt numbers every step that way, so
		// models cite them. It counts as the attempt the step reports on.
		return gradeAttempt(it, at)
	}
	return gradeOther(st, it, ref)
}

func gradeAttempt(it WorkItem, at Attempt) evidenceStrength {
	if at.ItemID == it.ID {
		return attemptStrength(at)
	}
	// A read is an observation, so it may settle any open item.
	if at.Read && inWindow(it, at) {
		return attemptStrength(at)
	}
	// An operation whose runtime-recorded evidence confirmed its outcome may
	// settle a step it reported during, as its snapshot always could on the
	// wake it finished.
	if at.OperationID != "" && at.Effect == EffectConfirmed && inWindow(it, at) {
		return evidenceStrong
	}
	// Verifying an unconfirmed item happens after it closed, necessarily
	// under another active item: a read-back made since the closure is
	// that item's verification, so it counts for it. A write never does.
	if it.Closure == ClosureUnconfirmed && at.Wake >= it.ClosedWake && attemptStrength(at) == evidenceStrong {
		return evidenceStrong
	}
	return evidenceNone
}

// gradeOther grades a cited wait, fact, or in-flight operation snapshot.
func gradeOther(st State, it WorkItem, ref string) evidenceStrength {
	if c, ok := continuationByRef(st, ref); ok {
		if c.Status != ContinuationSatisfied {
			return evidenceNone
		}
		if at, ok := attemptByExecution(st, c.CausedBy); ok && inWindow(it, at) {
			return evidenceStrong
		}
		return evidenceNone
	}
	if f, ok := factByRef(st, ref); ok {
		// The person's own answer is recorded as their unverified claim, which
		// is right for what the model may assert to others. It is still the
		// strongest word there is on whether their task's outcome happened, and
		// it is exactly what the finish check asks them for.
		if f.Status != FactVerified && !principalInput(f) {
			return evidenceNone
		}
		if factLinked(st, it, f) {
			return evidenceStrong
		}
		return evidenceNone
	}
	for _, snap := range st.OperationSnapshots {
		if snap.ID != ref {
			continue
		}
		if snap.Status == "completed" && len(snap.EvidenceRefs) > 0 {
			if at, ok := attemptByOperation(st, snap.ID); ok && inWindow(it, at) {
				return evidenceStrong
			}
		}
		return evidenceNone
	}
	return evidenceNone
}

func attemptStrength(at Attempt) evidenceStrength {
	switch {
	case at.Effect == EffectRefuted:
		return evidenceRefuting
	case at.Effect == EffectConfirmed:
		return evidenceStrong
	case at.Transport != TransportOK:
		return evidenceNone
	case at.Read:
		return evidenceStrong
	default:
		return evidenceWeak
	}
}

// factLinked reports whether a verified fact bears on this item: it was
// produced by reconciling one of the item's attempts, it is one the item's
// criteria name, or the person supplied it while the item was being worked.
func factLinked(st State, it WorkItem, f Fact) bool {
	for _, c := range it.Criteria {
		if c.Key == f.Key {
			return true
		}
	}
	for _, at := range st.Attempts {
		if inWindow(it, at) && at.ReconciliationEventID != "" && strings.HasPrefix(f.ID, at.ReconciliationEventID+":") {
			return true
		}
	}
	if strings.HasPrefix(f.ID, "user_input:") && !it.OpenedAt.IsZero() && !f.ObservedAt.Before(it.OpenedAt) {
		return true
	}
	return false
}

// principalInput reports whether a fact is something the person answered
// through request_input.
func principalInput(f Fact) bool {
	return strings.HasPrefix(f.ID, "user_input:")
}

func attemptByRef(st State, ref string) (Attempt, bool) {
	for _, at := range st.Attempts {
		if at.ID == ref || at.ExecutionEventID == ref || (at.ReconciliationEventID != "" && at.ReconciliationEventID == ref) {
			return at, true
		}
	}
	return Attempt{}, false
}

func attemptByExecution(st State, eventID string) (Attempt, bool) {
	for _, at := range st.Attempts {
		if at.ExecutionEventID == eventID {
			return at, true
		}
	}
	return Attempt{}, false
}

// attemptByResult resolves a finished operation's id, or one of the evidence
// refs it settled with, to the attempt that started it.
func attemptByResult(st State, ref string) (Attempt, bool) {
	if ref == "" {
		return Attempt{}, false
	}
	for _, at := range st.Attempts {
		if at.OperationID == ref || slices.Contains(at.EvidenceRefs, ref) {
			return at, true
		}
	}
	return Attempt{}, false
}

// stepOperationID finds the operation an "arrived while you waited" step
// reports on. The note is the runtime's own rendering of the operation's wake
// (describeSignal over the runner's payload), not anyone's free text.
var stepOperationID = regexp.MustCompile(`"operation":"(op_[A-Za-z0-9]+)"`)

// attemptByStep resolves a step handle ("e4") to the attempt the step reports
// on: the action it executed, or the operation whose finish it delivered. A
// step that is neither (a rejection, a runtime note) resolves to nothing.
func attemptByStep(st State, ref string) (Attempt, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(ref, "e"))
	if !strings.HasPrefix(ref, "e") || err != nil {
		return Attempt{}, false
	}
	i := n - st.Trimmed.Count - 1
	if i < 0 || i >= len(st.History) {
		return Attempt{}, false
	}
	ev := st.History[i]
	if at, ok := attemptByExecution(st, ev.ID); ok {
		return at, true
	}
	if ev.Loop == nil || ev.Loop.Code != "await_signal" {
		return Attempt{}, false
	}
	m := stepOperationID.FindStringSubmatch(ev.Note)
	if m == nil {
		return Attempt{}, false
	}
	return attemptByResult(st, m[1])
}

func attemptByOperation(st State, opID string) (Attempt, bool) {
	for _, ref := range st.Operations {
		if ref.ID == opID {
			return attemptByExecution(st, ref.CausedBy)
		}
	}
	return Attempt{}, false
}

// continuationByRef resolves a wait by its full id or its short handle
// ("w3", the third wait the task opened).
func continuationByRef(st State, ref string) (Continuation, bool) {
	for _, c := range st.Continuations {
		if c.ID == ref {
			return c, true
		}
	}
	if n, ok := shortIndex(ref, "w"); ok && n <= len(st.Continuations) {
		return st.Continuations[n-1], true
	}
	return Continuation{}, false
}

// factByRef resolves a fact by id, by "fact:<key>", or by bare key.
func factByRef(st State, ref string) (Fact, bool) {
	key := strings.TrimPrefix(ref, "fact:")
	for _, f := range st.World.Facts {
		if f.ID == ref || f.Key == key {
			return f, true
		}
	}
	return Fact{}, false
}

func shortIndex(ref, prefix string) (int, bool) {
	if !strings.HasPrefix(ref, prefix) {
		return 0, false
	}
	n, err := strconv.Atoi(ref[len(prefix):])
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// recordCommitment gives State.Commitments its writer. A commitment must cite
// the event it came from, and the runtime, not the model, decides its
// provenance: a promise read out of an outside party's message is recorded as
// unverified, however confidently the model restates it.
func recordCommitment(st *State, cp CommitmentProposal, now time.Time) {
	desc := strings.TrimSpace(cp.Description)
	party := strings.TrimSpace(cp.Party)
	if desc == "" || party == "" {
		st.Progress.notice("commitment refused: party and description are required")
		return
	}
	if cp.Direction != CommitmentMade && cp.Direction != CommitmentReceived {
		st.Progress.notice("commitment %q refused: direction must be made (we owe) or received (they owe)", clipRunes(desc, 60))
		return
	}
	src, ok := eventByRef(*st, cp.SourceEvent)
	if !ok {
		st.Progress.notice("commitment %q refused: cite the event or attempt it came from", clipRunes(desc, 60))
		return
	}
	c := Commitment{
		ID:          "cmt_" + strconv.Itoa(len(st.Commitments)+1),
		Description: clipRunes(desc, 300),
		Party:       clipRunes(party, 120),
		Direction:   cp.Direction,
		Status:      CommitmentActive,
		Evidence:    []string{src.ID},
		CreatedAt:   now,
		UpdatedAt:   now,
		Trust:       eventTrust(src),
	}
	if due, ok := parseDue(cp.Due); ok {
		c.By = due
	}
	for _, existing := range st.Commitments {
		if existing.Party == c.Party && existing.Description == c.Description && existing.Status == CommitmentActive {
			return
		}
	}
	st.Commitments = append(st.Commitments, c)
}

// eventTrust stamps how far a commitment's source can be believed. Only the
// task's own executed action is the runtime's word; anything that arrived from
// outside (a reply, a read of someone else's text) is their word.
func eventTrust(ev Event) string {
	if ev.EffectiveKind() == EventActionExecuted && ev.Action.Effect != shadway.EffectRead {
		return "runtime"
	}
	return "unverified"
}

func settleCommitment(st *State, s CommitmentSettle, now time.Time) {
	for i := range st.Commitments {
		c := st.Commitments[i]
		if c.ID != s.ID {
			continue
		}
		var resolution CommitmentResolution
		if s.Status == CommitmentDischarged {
			resolution = CommitmentFulfilled
			if s.Evidence == "" {
				st.Progress.notice("settle %s refused: cite the evidence that it was fulfilled", c.ID)
				return
			}
			if _, ok := eventByRef(*st, s.Evidence); !ok {
				if _, ok := factByRef(*st, s.Evidence); !ok {
					st.Progress.notice("settle %s refused: evidence %q not found", c.ID, s.Evidence)
					return
				}
			}
		}
		next, err := c.Transition(s.Status, resolution, now)
		if err != nil {
			st.Progress.notice("settle %s refused: %v", c.ID, err)
			return
		}
		if s.Evidence != "" {
			next.Evidence = append(next.Evidence, s.Evidence)
		}
		st.Commitments[i] = next
		return
	}
	st.Progress.notice("settle %q refused: no such commitment", s.ID)
}

// eventByRef resolves a history event by id, or an attempt handle to the event
// that executed it.
func eventByRef(st State, ref string) (Event, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Event{}, false
	}
	if at, ok := attemptByRef(st, ref); ok {
		ref = at.ExecutionEventID
	}
	if n, ok := shortIndex(ref, "e"); ok {
		return historyEvent(st, n)
	}
	for i := len(st.History) - 1; i >= 0; i-- {
		if st.History[i].ID == ref {
			return st.History[i], true
		}
	}
	return Event{}, false
}

func parseDue(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// checkFinish is the runtime's side of finish(success=true): the list of
// reasons the task is not done, empty when it is. Each item is judged on its
// own closure, so one verified item never vouches for the rest.
//
// Open replies do not block on their own: an item closed as confirmed may still
// have a wait open for a reply nobody needs. What blocks is an item that is not
// closed, or an operation still running, since its effect is not settled yet.
func checkFinish(task Task, st State) []string {
	var unmet []string
	if ds := checkSuccess(task.Mandate.Success, st.World); len(ds) > 0 {
		unmet = append(unmet, "success criteria unmet: "+describeDiscrepancies(ds))
	}

	if len(st.Plan.Items) == 0 {
		if !runHasStrongEvidence(st) {
			unmet = append(unmet, "nothing the runtime observed shows the goal happened: no confirmed effect, verified fact, answered wait, or successful read")
		}
	} else {
		dropped := 0
		for _, it := range st.Plan.Items {
			switch {
			case it.Status == WorkDropped:
				dropped++
				if it.DropReason == "" {
					unmet = append(unmet, it.ID+" was dropped without a reason")
				}
			case it.Status != WorkDone:
				unmet = append(unmet, fmt.Sprintf("%s (%s) is still %s", it.ID, it.Title, it.Status))
			case it.Closure == ClosureUnconfirmed:
				unmet = append(unmet, fmt.Sprintf("%s (%s) is unconfirmed: its effect was never verified", it.ID, it.Title))
			}
		}
		if dropped == len(st.Plan.Items) {
			unmet = append(unmet, "every item was dropped; nothing was accomplished")
		}
	}

	for _, c := range st.Commitments {
		switch {
		case c.Status == CommitmentDischarged || c.Status == CommitmentCanceled || c.Status == CommitmentBreached:
			// Settled, one way or the other. A breached promise is history, not an
			// open obligation: when AP misses the ACH date and pays three days
			// later, the goal still happened, and the items' own evidence says so.
		case c.Direction == CommitmentMade:
			unmet = append(unmet, fmt.Sprintf("%s: we still owe %s: %s (settle it or cancel it)", c.ID, c.Party, c.Description))
		default:
			unmet = append(unmet, fmt.Sprintf("%s: %s still owes us: %s (discharge it once fulfilled, or cancel it if it no longer matters)", c.ID, c.Party, c.Description))
		}
	}

	for _, ref := range st.Operations {
		if at, ok := attemptByExecution(st, ref.CausedBy); ok && at.ItemID != "" && st.Plan.terminalDropped(at.ItemID) {
			continue
		}
		unmet = append(unmet, fmt.Sprintf("operation %s (%s) is still running", ref.ID, ref.Kind))
	}
	return unmet
}

func (p WorkPlan) terminalDropped(id string) bool {
	i, ok := p.item(id)
	return ok && p.Items[i].Status == WorkDropped
}

// runHasStrongEvidence is the plan-less form of rule 2: some attempt, fact, or
// wait shows the runtime observed the outcome, not merely that a write went out.
func runHasStrongEvidence(st State) bool {
	for _, at := range st.Attempts {
		if attemptStrength(at) == evidenceStrong {
			return true
		}
	}
	for _, f := range st.World.Facts {
		if f.Status == FactVerified || principalInput(f) {
			return true
		}
	}
	for _, c := range st.Continuations {
		if c.Status == ContinuationSatisfied {
			return true
		}
	}
	return false
}

// onlyUnconfirmed reports whether every unmet finish reason is an unconfirmed
// closure, the one case a person can settle by confirming what happened.
func onlyUnconfirmed(st State, unmet []string) bool {
	if len(unmet) == 0 {
		return false
	}
	for _, u := range unmet {
		if !strings.Contains(u, "is unconfirmed") {
			return false
		}
	}
	return true
}

// itemOf returns the item an attempt belongs to, for rendering.
func (p WorkPlan) itemOf(id string) (WorkItem, bool) {
	i, ok := p.item(id)
	if !ok {
		return WorkItem{}, false
	}
	return p.Items[i], true
}
