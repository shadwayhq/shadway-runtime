package agent

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"
)

// The epistemic layer is how a multi-week case holds its understanding: what
// it is trying to learn (Issues), what it currently believes and how strongly
// (Assertions with a runtime-computed EpistemicStatus), and what it still
// needs to find out (InformationNeeds). It is deliberately separate from the
// WorldState fact/claim layer in state.go: that layer answers "what is the
// current value of key K", while this layer answers "which propositions of the
// case are settled, contested, or open, and against which authority".
//
// The load-bearing rule mirrors the rest of Shadway: the MODEL proposes
// assertions and the links between them and their evidence; the RUNTIME
// disposes the epistemic status. A model can say "this signed agreement
// supports the claim that there is no repayment clause"; only ComputeStatus,
// reading the evidence's class and authenticity relative to the claim's class,
// decides whether that makes the claim established. The model can never write
// a status directly.

// ClaimClass is what KIND of proposition an assertion makes. It is the axis
// that decides which sources are authoritative for it: a contractual term is
// settled by the signed agreement and nothing else; a bank balance by an
// account record and nothing else. There is no global source ranking —
// authority is always relative to the claim class.
type ClaimClass string

// Claim classes.
const (
	// ClaimContractualTerm: a term of an agreement between parties (a fee, a
	// repayment obligation, a deadline the contract sets).
	ClaimContractualTerm ClaimClass = "contractual_term"
	// ClaimLegalRequirement: what a statute or regulation requires.
	ClaimLegalRequirement ClaimClass = "legal_requirement"
	// ClaimInstitutionPolicy: an institution's own published rule or policy.
	ClaimInstitutionPolicy ClaimClass = "institution_policy"
	// ClaimAccountState: the state of an account held with a third party (a
	// balance, a status, a posted charge).
	ClaimAccountState ClaimClass = "account_state"
	// ClaimStatementByParty: what a party said. The proposition is the saying,
	// not the truth of what was said — so the party's own correspondence is the
	// authoritative primary record of it.
	ClaimStatementByParty ClaimClass = "statement_by_party"
	// ClaimEventOccurred: that a described event happened (a payment posted, a
	// message was sent, a withdrawal was filed).
	ClaimEventOccurred ClaimClass = "event_occurred"
	// ClaimUserCircumstance: a fact about the principal's own situation that
	// the principal is the source of.
	ClaimUserCircumstance ClaimClass = "user_circumstance"
	// ClaimInternalDecision: a decision made inside the principal organization.
	ClaimInternalDecision ClaimClass = "internal_decision"
)

var claimClasses = map[ClaimClass]bool{
	ClaimContractualTerm: true, ClaimLegalRequirement: true, ClaimInstitutionPolicy: true,
	ClaimAccountState: true, ClaimStatementByParty: true, ClaimEventOccurred: true,
	ClaimUserCircumstance: true, ClaimInternalDecision: true,
}

// Valid reports whether c is a known claim class.
func (c ClaimClass) Valid() bool { return claimClasses[c] }

// AssertionKind records who or what made an assertion. It is orthogonal to the
// assertion's status: a counterparty asserting a fact does not make it
// established, and the model inferring one does not make it unsupported —
// status comes from the evidence, this only records the origin.
type AssertionKind string

// Assertion kinds.
const (
	AssertedByCounterparty AssertionKind = "counterparty"
	AssertedByModel        AssertionKind = "model"
	AssertedByHuman        AssertionKind = "human"
	AssertedByActor        AssertionKind = "actor"
)

var assertionKinds = map[AssertionKind]bool{
	AssertedByCounterparty: true, AssertedByModel: true, AssertedByHuman: true, AssertedByActor: true,
}

// Valid reports whether k is a known assertion kind.
func (k AssertionKind) Valid() bool { return assertionKinds[k] }

// EpistemicStatus is how strongly a claim is believed, relative to its class.
// It is always computed by ComputeStatus from the claim's supporting and
// contradicting evidence; it is never written by the model.
type EpistemicStatus string

// Epistemic statuses, strongest first.
const (
	// StatusEstablished: an authoritative primary source of verified origin
	// supports the claim, it is current, and no authoritative source
	// contradicts it. This is the only status that lets a high-consequence
	// action rely on the claim without further check.
	StatusEstablished EpistemicStatus = "established"
	// StatusCorroborated: at least two primary supports from independent
	// origins agree, but none is both authoritative and of verified origin.
	StatusCorroborated EpistemicStatus = "corroborated"
	// StatusPlausible: a single primary support, or any support for a claim the
	// principal is themselves the source of.
	StatusPlausible EpistemicStatus = "plausible"
	// StatusUncertain: only weak support (a report, a general web page, an
	// unverified user document) — enough to note, not to act on.
	StatusUncertain EpistemicStatus = "uncertain"
	// StatusDisputed: authoritative-or-primary evidence supports the claim AND
	// other such evidence contradicts it. The disagreement is the finding.
	StatusDisputed EpistemicStatus = "disputed"
	// StatusContradicted: an authoritative source contradicts the claim and no
	// authoritative source supports it.
	StatusContradicted EpistemicStatus = "contradicted"
	// StatusUnsupported: the claim has no supporting evidence at all.
	StatusUnsupported EpistemicStatus = "unsupported"
	// StatusStale: the claim would be established, but its qualifying evidence
	// is out of date for the claim it backs.
	StatusStale EpistemicStatus = "stale"
)

var epistemicStatuses = map[EpistemicStatus]bool{
	StatusEstablished: true, StatusCorroborated: true, StatusPlausible: true, StatusUncertain: true,
	StatusDisputed: true, StatusContradicted: true, StatusUnsupported: true, StatusStale: true,
}

// Valid reports whether s is a known epistemic status.
func (s EpistemicStatus) Valid() bool { return epistemicStatuses[s] }

// Assertion is one proposition the case holds, its class, the evidence linked
// to it, and the runtime-computed status. The model proposes Statement, Class,
// Kind, and the Supports/Contradicts evidence links; Status and Security are
// the runtime's to compute and the model can never set them.
type Assertion struct {
	ID string `json:"id"`
	// MandateID is read metadata the storage layer fills; see Issue.MandateID.
	MandateID string        `json:"mandate_id,omitempty"`
	Statement string        `json:"statement"`
	Class     ClaimClass    `json:"class"`
	Kind      AssertionKind `json:"kind"`
	// AssertedByRef points at the counterparty or actor that made the assertion
	// when Kind is not model — routing/provenance, not authority.
	AssertedByRef string `json:"asserted_by_ref,omitempty"`
	// Status is computed by ComputeStatus over the resolved Supports/Contradicts
	// evidence. A zero value means "not yet computed", never "established".
	Status EpistemicStatus `json:"status,omitempty"`
	// Supports and Contradicts are evidence ids. They are links the model
	// proposes; the runtime resolves them to EvidenceRefs and computes status.
	Supports    []string `json:"supports,omitempty"`
	Contradicts []string `json:"contradicts,omitempty"`
	// IssueID ties the assertion to the issue it bears on, if any.
	IssueID string `json:"issue_id,omitempty"`
	// Security is the join of every support's confidentiality, so anything that
	// relies on this assertion inherits the strictest label of what backs it.
	// The runtime computes it; the model cannot lower it.
	Security  shadway.SecurityLabel `json:"security,omitzero"`
	CreatedAt time.Time             `json:"created_at,omitzero"`
}

// IssueState is where an open question stands. The states are ordered: an
// issue only advances (open → awaiting_response → response_received →
// answered → resolved), except that moot is a terminal off-ramp for a
// question the case no longer needs answered.
type IssueState string

// Issue states.
const (
	IssueOpen             IssueState = "open"
	IssueAwaitingResponse IssueState = "awaiting_response"
	IssueResponseReceived IssueState = "response_received"
	IssueAnswered         IssueState = "answered"
	IssueResolved         IssueState = "resolved"
	IssueMoot             IssueState = "moot"
)

// issueRank orders the advancing states so a projection can take the maximum
// reached without moving an issue backwards. moot and resolved are terminal
// and handled before this map is consulted.
var issueRank = map[IssueState]int{
	IssueOpen: 0, IssueAwaitingResponse: 1, IssueResponseReceived: 2, IssueAnswered: 3, IssueResolved: 4,
}

var issueStates = map[IssueState]bool{
	IssueOpen: true, IssueAwaitingResponse: true, IssueResponseReceived: true,
	IssueAnswered: true, IssueResolved: true, IssueMoot: true,
}

// Valid reports whether s is a known issue state.
func (s IssueState) Valid() bool { return issueStates[s] }

// Issue is a question the case is working to answer, and its state in the
// back-and-forth. AskedOf is the counterparty the question was put to;
// AskedEvidenceID is the message that asked it; AnsweredEvidenceID is the
// message that answered it, once one does.
type Issue struct {
	ID string `json:"id"`
	// MandateID is read metadata the storage layer fills so a public read can
	// name the owning mandate. The writer takes the mandate from the task, not
	// from this field, so a resolver never needs to set it.
	MandateID          string     `json:"mandate_id,omitempty"`
	Question           string     `json:"question"`
	Class              ClaimClass `json:"class,omitempty"`
	State              IssueState `json:"state"`
	AskedOf            string     `json:"asked_of,omitempty"`
	AskedEvidenceID    string     `json:"asked_evidence_id,omitempty"`
	AnsweredEvidenceID string     `json:"answered_evidence_id,omitempty"`
	CreatedAt          time.Time  `json:"created_at,omitzero"`
}

// IssueSignal is one thing that happened bearing on an issue's state: a reply
// from a counterparty. IssueID is the issue the synthesis pass judged the
// reply to address, empty if the reply did not address any tracked issue.
// Substantive is the synthesis pass's judgment that the reply actually answers
// the question rather than acknowledging it ("we're looking into it" is a
// response, not an answer).
type IssueSignal struct {
	FromCounterpartyID string `json:"from_counterparty_id"`
	IssueID            string `json:"issue_id,omitempty"`
	Substantive        bool   `json:"substantive"`
	EvidenceID         string `json:"evidence_id,omitempty"`
}

// Project advances an issue over the signals received since it was last
// projected and returns the new issue. It is pure and monotonic: an issue
// never moves backwards, resolved and moot are terminal, and a reply that
// addresses the wrong issue — or only acknowledges the right one — lands at
// response_received, never answered. Only a substantive reply to THIS issue
// from the counterparty it was asked of reaches answered.
func (iss Issue) Project(signals []IssueSignal) Issue {
	if iss.State == IssueResolved || iss.State == IssueMoot {
		return iss
	}
	best := iss.State
	if best == "" {
		best = IssueOpen
	}
	// Asking the question is itself the open → awaiting_response transition.
	if iss.AskedEvidenceID != "" && issueRank[best] < issueRank[IssueAwaitingResponse] {
		best = IssueAwaitingResponse
	}
	for _, s := range signals {
		if s.FromCounterpartyID == "" || s.FromCounterpartyID != iss.AskedOf {
			continue
		}
		if s.IssueID == iss.ID && s.Substantive {
			if issueRank[best] < issueRank[IssueAnswered] {
				best = IssueAnswered
			}
			if iss.AnsweredEvidenceID == "" {
				iss.AnsweredEvidenceID = s.EvidenceID
			}
			continue
		}
		if issueRank[best] < issueRank[IssueResponseReceived] {
			best = IssueResponseReceived
		}
	}
	iss.State = best
	return iss
}

// NeedStatus is where an information need stands within a resolver run.
type NeedStatus string

// Need statuses.
const (
	// NeedOpen: still to be attempted.
	NeedOpen NeedStatus = "open"
	// NeedSatisfied: retrieval produced evidence that answers it.
	NeedSatisfied NeedStatus = "satisfied"
	// NeedUnsatisfiableThisWake: could not be attempted this wake (denied,
	// budget exhausted) but may be retried on a later wake.
	NeedUnsatisfiableThisWake NeedStatus = "unsatisfiable_this_wake"
	// NeedUnsatisfiable: no granted source can answer it; it will not be retried.
	NeedUnsatisfiable NeedStatus = "unsatisfiable"
)

var needStatuses = map[NeedStatus]bool{
	NeedOpen: true, NeedSatisfied: true, NeedUnsatisfiableThisWake: true, NeedUnsatisfiable: true,
}

// Valid reports whether s is a known need status.
func (s NeedStatus) Valid() bool { return needStatuses[s] }

// InformationNeed is one thing the case must learn to move an issue forward.
// RequiredClasses and Domains constrain which sources can answer it, so the
// router never sends a need to a source that cannot possibly satisfy it.
// Disconfirming marks a need whose point is to look for evidence AGAINST a
// current belief — the resolver must not declare a case sufficient while a
// disconfirming need is unattempted and rounds remain.
type InformationNeed struct {
	ID string `json:"id"`
	// MandateID is read metadata the storage layer fills; see Issue.MandateID.
	MandateID       string                     `json:"mandate_id,omitempty"`
	Question        string                     `json:"question"`
	IssueID         string                     `json:"issue_id,omitempty"`
	RequiredClasses []epistemic.SourceClass    `json:"required_classes,omitempty"`
	Domains         []source.InformationDomain `json:"domains,omitempty"`
	Disconfirming   bool                       `json:"disconfirming,omitempty"`
	Status          NeedStatus                 `json:"status"`
	Rounds          int                        `json:"rounds,omitempty"`
	CreatedAt       time.Time                  `json:"created_at,omitzero"`
}

// Bounds on the working set the compiler carries and the staging the resolver
// accumulates per wake. They keep a prompt and a checkpoint bounded regardless
// of how large the canonical Postgres record grows.
const (
	// MaxWorkingSetSummaryRunes bounds EpistemicWorkingSet.Summary.
	MaxWorkingSetSummaryRunes = 1200
	// MaxWorkingSetRecords bounds how many issues + assertions + needs the
	// reader loads into a working set for one wake.
	MaxWorkingSetRecords = 60
	// MaxStagedCandidates bounds how many search candidates one wake stages.
	MaxStagedCandidates = 40
)

// EpistemicWorkingSet is the bounded projection of the canonical epistemic
// record that rides in State across a sleep. The canonical issues, assertions,
// evidence, and needs live in Postgres; this holds only the ids the current
// wake is working with plus the per-wake and per-mandate research spend the
// resolver budgets against. The reader rebuilds it each wake, so it never
// grows without bound.
type EpistemicWorkingSet struct {
	ActiveIssueIDs     []string `json:"active_issue_ids,omitempty"`
	ActiveAssertionIDs []string `json:"active_assertion_ids,omitempty"`
	OpenNeedIDs        []string `json:"open_need_ids,omitempty"`
	// ChangedThisWake lists the ids the resolver touched this wake, so the
	// brief can foreground what just moved.
	ChangedThisWake []string `json:"changed_this_wake,omitempty"`
	// Summary is a short human-readable state of the case, bounded by
	// MaxWorkingSetSummaryRunes.
	Summary string `json:"summary,omitempty"`
	// ResearchSpentThisWakeNanoUSD and ResearchSpentTotalNanoUSD are the
	// resolver's spend tallies; the per-wake one resets each wake and the total
	// persists for the mandate.
	ResearchSpentThisWakeNanoUSD int64 `json:"research_spent_this_wake_nano_usd,omitempty"`
	ResearchSpentTotalNanoUSD    int64 `json:"research_spent_total_nano_usd,omitempty"`
	// ResolverRoundsTotal is the lifetime count of resolver rounds run.
	ResolverRoundsTotal int `json:"resolver_rounds_total,omitempty"`
}

// Excerpt is a span of an artifact's text pulled in for the model to read
// (the resolver's fetched spans, an inspect_evidence result). It rides in
// staging for one wake and is never persisted in State.
type Excerpt struct {
	ArtifactID string           `json:"artifact_id"`
	Locator    artifact.Locator `json:"locator"`
	Text       string           `json:"text"`
}

// EpistemicStaging is the per-wake scratch the resolver fills and the compiler
// reads, cleared before every SaveState so bytes and candidate snippets never
// persist in the checkpoint. The reader loads last round's records here; the
// resolver appends this round's; the compiler renders the brief from it.
type EpistemicStaging struct {
	Issues     []Issue               `json:"issues,omitempty"`
	Assertions []Assertion           `json:"assertions,omitempty"`
	Evidence   []shadway.EvidenceRef `json:"evidence,omitempty"`
	Needs      []InformationNeed     `json:"needs,omitempty"`
	Candidates []source.Candidate    `json:"candidates,omitempty"`
	Excerpts   []Excerpt             `json:"excerpts,omitempty"`
	// Inspected is raw history the planner asked to see again (an item's
	// events, or specific steps) through the inspect tool. It comes from
	// State.History, so staging it needs no IO.
	Inspected []InspectedEvent `json:"inspected,omitempty"`
}

// InspectedEvent is one history event staged for re-reading, with its 1-based
// position in history (the e<n> handle the prompt uses).
type InspectedEvent struct {
	Index int   `json:"index"`
	Event Event `json:"event"`
}

// authoritativeClasses maps a claim class to the source classes that can
// settle it. This table IS the "authority is relative to the claim" rule: a
// signed agreement is authoritative for a contractual term and irrelevant to a
// bank balance; an account record is the reverse. A source class absent from a
// claim's set can never take that claim past plausible on its own.
var authoritativeClasses = map[ClaimClass]map[epistemic.SourceClass]bool{
	ClaimContractualTerm:   {epistemic.SourceSignedAgreement: true},
	ClaimLegalRequirement:  {epistemic.SourceGovernmentAuthority: true},
	ClaimInstitutionPolicy: {epistemic.SourceInstitutionPolicy: true, epistemic.SourceGovernmentAuthority: true},
	ClaimAccountState:      {epistemic.SourceAccountRecord: true, epistemic.SourceInternalRecord: true},
	ClaimStatementByParty:  {epistemic.SourceCorrespondence: true},
	ClaimEventOccurred:     {epistemic.SourceCorrespondence: true, epistemic.SourceInternalRecord: true, epistemic.SourceAccountRecord: true},
	ClaimUserCircumstance:  {epistemic.SourceUserProvidedDocument: true, epistemic.SourceCorrespondence: true},
	ClaimInternalDecision:  {epistemic.SourceInternalRecord: true, epistemic.SourceCorrespondence: true},
}

// countsAsAuthoritative reports whether one piece of evidence is an
// authoritative primary record for a claim of the given class. A counterparty's
// own correspondence is authoritative only for a statement BY that party;
// for every other claim class a counterparty email is at best plausible, so it
// can never launder a counterparty's say-so into an established contractual
// term or account balance.
func countsAsAuthoritative(class ClaimClass, e shadway.EvidenceRef) bool {
	if !authoritativeClasses[class][e.Quality.SourceClass] {
		return false
	}
	if e.Quality.Directness != epistemic.DirectnessPrimary {
		return false
	}
	if e.Quality.SourceClass == epistemic.SourceCorrespondence && e.CounterpartyID != "" && class != ClaimStatementByParty {
		return false
	}
	return true
}

// ComputeStatus is the class-relative status computation: given a claim's class
// and the evidence linked for and against it, it returns how strongly the claim
// stands. It is pure and total, and it is the ONLY place a status is decided —
// the model proposes the links, this disposes the status.
//
// Precedence, strongest signal first:
//   - no support at all → unsupported;
//   - an authoritative contradiction outranks weaker support → disputed if
//     authoritative support also exists, else contradicted;
//   - an authoritative primary support of verified origin, current, with no
//     authoritative contradiction → established (disputed if a primary source
//     contradicts it);
//   - the same but stale → stale;
//   - two or more primary supports from independent origins → corroborated;
//   - one primary support, or any support for a user's own circumstance →
//     plausible;
//   - only weak sources → uncertain.
func ComputeStatus(class ClaimClass, supports, contradicts []shadway.EvidenceRef) EpistemicStatus {
	if len(supports) == 0 {
		return StatusUnsupported
	}

	authSupport := false
	for _, e := range supports {
		if countsAsAuthoritative(class, e) {
			authSupport = true
			break
		}
	}
	authContra := false
	for _, e := range contradicts {
		if countsAsAuthoritative(class, e) {
			authContra = true
			break
		}
	}
	if authContra {
		if authSupport {
			return StatusDisputed
		}
		return StatusContradicted
	}

	// A primary contradiction that is not authoritative still turns an
	// otherwise-strong claim into a dispute rather than letting it stand.
	primaryContra := false
	for _, e := range contradicts {
		if e.Quality.Directness == epistemic.DirectnessPrimary {
			primaryContra = true
			break
		}
	}

	authVerifiedFresh, authVerifiedStale := false, false
	for _, e := range supports {
		if !countsAsAuthoritative(class, e) {
			continue
		}
		if !e.Quality.Authenticity.AtLeast(epistemic.AuthenticityVerifiedCounterparty) {
			continue
		}
		if e.Quality.Freshness == epistemic.FreshnessStale {
			authVerifiedStale = true
		} else {
			authVerifiedFresh = true
		}
	}
	if authVerifiedFresh {
		if primaryContra {
			return StatusDisputed
		}
		return StatusEstablished
	}
	if authVerifiedStale {
		return StatusStale
	}

	// Corroboration needs two primary supports from DISTINCT origins. Evidence
	// with no origin group cannot claim independence, so all such supports
	// collapse into one anonymous group and cannot corroborate each other.
	origins := make(map[string]bool)
	anonymousPrimary := 0
	primarySupport := false
	for _, e := range supports {
		if e.Quality.Directness != epistemic.DirectnessPrimary {
			continue
		}
		primarySupport = true
		if e.OriginGroup == "" {
			anonymousPrimary++
			continue
		}
		origins[e.OriginGroup] = true
	}
	distinctOrigins := len(origins)
	if anonymousPrimary > 0 {
		distinctOrigins++
	}
	if distinctOrigins >= 2 {
		if primaryContra {
			return StatusDisputed
		}
		return StatusCorroborated
	}

	if primarySupport || class == ClaimUserCircumstance {
		if primaryContra && primarySupport {
			return StatusDisputed
		}
		return StatusPlausible
	}
	return StatusUncertain
}

// EpistemicReader loads the canonical epistemic record for a task into a
// bounded working set plus the staging the compiler renders the brief from.
// The canonical issues, assertions, evidence, and needs live in Postgres; this
// port reads them, so the loop stays pure over State and does its I/O in a
// step. It is an OPTIONAL seam: a nil reader leaves the epistemic layer empty,
// exactly the behavior before this seam existed. Wiring one adds a wake step,
// so it ships with an AppVersion bump.
type EpistemicReader interface {
	// LoadWorkingSet returns the working set to carry in State and the staging
	// to render this wake. It runs inside a DBOS step, so it MUST be
	// deterministic: bounded (see MaxWorkingSetRecords, MaxStagedCandidates) and
	// ordered, so a replay reads back the same records in the same order.
	LoadWorkingSet(ctx context.Context, taskID string) (EpistemicWorkingSet, EpistemicStaging, error)
}

// EpistemicWriter commits a wake's staged issues, assertions, evidence, and
// needs to the canonical Postgres record and returns the refreshed working set.
// It is OPTIONAL and, like the reader, adds a step and ships with an AppVersion
// bump.
type EpistemicWriter interface {
	// Apply writes staging idempotently, keyed by the records' derived ids, so a
	// retried step neither duplicates a row nor rewrites one already written.
	// It returns the working set reflecting the commit.
	Apply(ctx context.Context, taskID string, staging EpistemicStaging) (EpistemicWorkingSet, error)
}

// MaxInspectEvidenceIDs bounds how many evidence rows one inspect_evidence
// request may pull. Reading a handful of spans is enough to check a figure or
// a clause before acting; a larger ask is the resolver's job, not a control
// tool's.
const MaxInspectEvidenceIDs = 3

// InspectRequest is a plan's inspect_evidence control tool: a request to read
// the underlying text of evidence the planner has only seen summarized, before
// it commits to an action. It is EXCLUSIVE — a plan that sets it takes no
// actions and does not steer the loop that cycle. The runtime resolves it to
// excerpts (through [EvidenceReader]), stages them, recompiles the brief, and
// asks the planner again, so the next plan is made on the strength of what was
// actually read.
//
// Exactly one form is used: EvidenceIDs names up to MaxInspectEvidenceIDs
// evidence rows to read, or ArtifactID with Locator addresses a span of one
// artifact directly.
type InspectRequest struct {
	EvidenceIDs []string         `json:"evidence_ids,omitempty"`
	ArtifactID  string           `json:"artifact_id,omitempty"`
	Locator     artifact.Locator `json:"locator,omitzero"`
	// ItemID re-reads every recorded step of one work item; EventRefs re-reads
	// specific steps by their e<n> handle. Both read State.History, so they
	// need no EvidenceReader: the detail an item's summary dropped is still in
	// the task's own record, unless the step is old enough to be trimmed
	// (see trimHistory).
	ItemID    string   `json:"item_id,omitempty"`
	EventRefs []string `json:"event_refs,omitempty"`
}

// historical reports whether the request reads the task's own history rather
// than evidence.
func (r InspectRequest) historical() bool {
	return r.ItemID != "" || len(r.EventRefs) > 0
}

// Valid reports whether the request uses exactly one well-formed addressing
// form: a bounded, non-empty id list, or an artifact id. A request that mixes
// the forms or names too many ids is refused rather than truncated, so a
// mistaken over-ask never silently reads a subset.
func (r InspectRequest) Valid() bool {
	if r.historical() {
		return len(r.EvidenceIDs) == 0 && r.ArtifactID == "" && len(r.EventRefs) <= maxInspectEventRefs
	}
	if len(r.EvidenceIDs) > 0 {
		return len(r.EvidenceIDs) <= MaxInspectEvidenceIDs && r.ArtifactID == ""
	}
	return r.ArtifactID != ""
}

// EvidenceReader resolves an [InspectRequest] to the excerpts the planner reads.
// It reads only within the task's mandate — an evidence id or artifact of
// another mandate resolves to nothing, never to another case's text. It runs
// inside a DBOS step (it reads representations), so it MUST be deterministic:
// the same request yields the same excerpts in the same order. It is OPTIONAL;
// a nil reader makes inspect_evidence a no-op, exactly the behavior before the
// seam existed.
type EvidenceReader interface {
	Excerpt(ctx context.Context, taskID string, req InspectRequest) ([]Excerpt, error)
}
