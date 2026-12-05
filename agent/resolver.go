package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/ledger"
	"github.com/shadwayhq/shadway-runtime/retrieval"
	"github.com/shadwayhq/shadway-runtime/source"
)

// The resolver is the two-pass evidence loop that runs before the planner on
// each wake (wake step 8): it turns the case's open information needs into
// retrievals against the mandate's authorized sources, then turns what it
// fetched into assertions and evidence. The same rule as the rest of Shadway
// governs it — the model proposes, the runtime disposes:
//
//   - The RESEARCH PLANNER proposes which staged candidates to fetch and which
//     searches to run. The runtime constrains it twice: it may fetch only a
//     candidate a prior search already staged, and it may search only an
//     instance the router selected from the mandate's granted sources. A fetch
//     of an unstaged ref or a search of an unrouted instance is dropped, not
//     honored — a staged candidate is a name, never a standing right.
//   - The RETRIEVAL GATEWAY (pure, in the retrieval package) rules on every
//     request before any adapter runs; a denial is recorded and the need is
//     marked unsatisfiable this wake, never parked.
//   - The SYNTHESIZER proposes assertions and the evidence spans that back
//     them, over the artifacts fetched THIS ROUND only, so an assertion can
//     never cite evidence produced by the same inference that proposed
//     retrieving it. The runtime computes each assertion's status; the model
//     cannot.
//
// A round is plan → route → gateway → retrieve → synthesize → apply. The
// resolver runs rounds until the synthesizer calls the case sufficient with no
// disconfirming need left unattempted, or a bound (rounds, retrievals, or
// research spend) is reached.

// Resolver default bounds, applied when [Config] leaves them zero.
const (
	// DefaultMaxResolverRounds bounds plan→retrieve→synthesize rounds per wake.
	// Four rounds is enough to fetch what a first search surfaced and follow one
	// lead it opened; past that the case is waiting on the world, not on more
	// searching.
	DefaultMaxResolverRounds = 4
	// DefaultMaxRetrievalsPerRound bounds fetches+searches issued in one round.
	DefaultMaxRetrievalsPerRound = 6
	// DefaultMaxRetrievalsPerWake bounds fetches+searches across a whole wake.
	DefaultMaxRetrievalsPerWake = 12
	// DefaultResolverBudgetPerWakeNanoUSD caps research spend in one wake at
	// $0.50, so a single wake cannot run away with retrieval cost.
	DefaultResolverBudgetPerWakeNanoUSD = 500_000_000
)

// --- Injected ports -----------------------------------------------------------

// ResearchPlanner is the model's first resolver pass. It reads the case brief
// and the routed sources and proposes a [ResearchPlan]: which staged candidates
// to fetch and which searches to run. It proposes only; the runtime validates
// the proposal against what is staged and routed and rules every request through
// the retrieval gateway.
type ResearchPlanner interface {
	Plan(ctx context.Context, p shadway.Prompt) (ResearchPlan, error)
}

// Synthesizer is the model's second resolver pass. Over the artifacts fetched
// this round it proposes a [Synthesis]: the assertions to record, the evidence
// spans that back them, issue updates, further needs, and its sufficiency
// verdict. It proposes the links; the runtime computes each assertion's status.
type Synthesizer interface {
	Synthesize(ctx context.Context, p shadway.Prompt) (Synthesis, error)
}

// SourceCatalog lists the source instances a task may retrieve from — the
// mandate's granted instances, as the control plane records them. The router
// intersects these with the case's needs to decide which the planner may search.
// It runs inside a DBOS step, so it MUST be deterministic and ordered.
type SourceCatalog interface {
	Instances(ctx context.Context, taskID string) ([]source.Instance, error)
}

// Retriever runs one allowed search or fetch against a source adapter and
// returns what it produced plus the ledger record of it. It is the resolver's
// door to the retrieval package: the concrete implementation wraps
// [retrieval.Retriever], evaluating the gateway, resolving the credential
// just-in-time, calling the adapter, storing any fetched object, and building
// the ledger record. The port keeps the loop testable and free of vendor wiring.
//
// Both methods run inside a DBOS step (they do I/O). A gateway denial is not an
// error: it comes back on the Record with Allowed false, so the resolver can
// ledger the refused request and mark its need unsatisfiable this wake. The
// error return is for infrastructure failure only.
type Retriever interface {
	Search(ctx context.Context, req RetrievalSearch) (RetrievalSearchResult, error)
	Fetch(ctx context.Context, req RetrievalFetch) (RetrievalFetchResult, error)
}

// RetrievalSearch is one search the resolver asks the [Retriever] to run. The
// resolver owns every field: the task carries the signed authority and the
// credential bindings, the instance came from the routed catalog, the request
// is the planner's (validated), the operation id is deterministic, and the
// budget is the running retrieval tally the gateway's limits are checked against.
type RetrievalSearch struct {
	Task        Task
	Instance    source.Instance
	Request     source.SearchRequest
	OperationID string
	Budget      retrieval.RetrievalState
}

// RetrievalSearchResult is what one search produced: the bounded candidates
// (staged for a later round's fetch, never stored as artifacts) and the ledger
// record of the request, allowed or denied.
type RetrievalSearchResult struct {
	Candidates []source.Candidate
	Record     ledger.Retrieval
}

// RetrievalFetch is one fetch the resolver asks the [Retriever] to run. Ref
// must name a candidate a prior round staged; the resolver enforces that before
// calling, and the gateway and the adapter's native authorization enforce it
// again.
type RetrievalFetch struct {
	Task        Task
	Instance    source.Instance
	Ref         source.Ref
	Options     source.FetchOptions
	OperationID string
	Budget      retrieval.RetrievalState
}

// RetrievalFetchResult is what one fetch produced: the id of the stored
// artifact and a bounded excerpt of its extracted text for the synthesizer to
// read this wake (the bytes stay in the artifact store; only this bounded span
// rides in per-wake staging). Record is the ledger account, allowed or denied.
type RetrievalFetchResult struct {
	ArtifactID string
	Locator    artifact.Locator
	Text       string
	Record     ledger.Retrieval
}

// ResearchCompiler assembles a resolver pass's prompt from the task, the
// staged epistemic scratch, and the routed sources. It is the resolver's
// counterpart to [ContextCompiler] and carries the same purity contract: it
// runs in the workflow body, so it must be a pure function of its arguments.
type ResearchCompiler interface {
	Compile(task Task, st State, routes []retrieval.Route, catalog []source.Instance) (shadway.Prompt, error)
}

// --- Value types --------------------------------------------------------------

// ResearchPlan is the [ResearchPlanner]'s proposal for one round: candidates to
// fetch, searches to run, and any needs it wants opened. Truncated reports the
// model stopped at its output budget, so the proposal is half-written and must
// not be acted on.
type ResearchPlan struct {
	Fetches   []source.Ref            `json:"fetches,omitempty"`
	Searches  []PlannedSearch         `json:"searches,omitempty"`
	Needs     []InformationNeed       `json:"needs,omitempty"`
	Truncated bool                    `json:"truncated,omitempty"`
	Inference *shadway.InferenceUsage `json:"inference,omitempty"`
}

// PlannedSearch pairs a search request with the instance it runs against. The
// planner names an instance by id; the runtime allows it only if the router
// selected that instance for a current need.
type PlannedSearch struct {
	SourceInstanceID string               `json:"source_instance_id"`
	Request          source.SearchRequest `json:"request"`
}

// EvidenceRole is what a cited span does for an assertion: back it or cut
// against it.
type EvidenceRole string

// Evidence roles.
const (
	EvidenceSupports    EvidenceRole = "supports"
	EvidenceContradicts EvidenceRole = "contradicts"
)

// EvidenceSpan is one located citation the synthesizer proposes: which fetched
// artifact, where in it, a short excerpt, and the role it plays for the
// assertion it backs. The runtime resolves it to a [shadway.EvidenceRef],
// computing its quality and security; the model supplies only the location and
// the role.
type EvidenceSpan struct {
	AssertionID    string           `json:"assertion_id,omitempty"`
	ArtifactID     string           `json:"artifact_id"`
	Locator        artifact.Locator `json:"locator"`
	Excerpt        string           `json:"excerpt,omitempty"`
	Role           EvidenceRole     `json:"role"`
	CounterpartyID string           `json:"counterparty_id,omitempty"`
}

// ResearchVerdict is the synthesizer's judgment of whether the case has learned
// enough to stop resolving this wake.
type ResearchVerdict string

// Research verdicts.
const (
	VerdictSufficient   ResearchVerdict = "sufficient"
	VerdictInsufficient ResearchVerdict = "insufficient"
)

// Synthesis is the [Synthesizer]'s output over the artifacts fetched this
// round: the assertions to record, the spans that back them, issue updates,
// further needs, its sufficiency verdict, and the gaps that remain. Truncated
// reports a half-written output that must not be applied.
type Synthesis struct {
	Assertions    []Assertion             `json:"assertions,omitempty"`
	EvidenceSpans []EvidenceSpan          `json:"evidence_spans,omitempty"`
	Issues        []Issue                 `json:"issues,omitempty"`
	Needs         []InformationNeed       `json:"needs,omitempty"`
	Verdict       ResearchVerdict         `json:"verdict,omitempty"`
	Gaps          []string                `json:"gaps,omitempty"`
	Truncated     bool                    `json:"truncated,omitempty"`
	Inference     *shadway.InferenceUsage `json:"inference,omitempty"`
}

// --- Pure logic ---------------------------------------------------------------

// validatedPlan is a research plan reduced to the requests the runtime will
// actually issue, plus the machine-readable reasons any were dropped. The
// reasons feed a research_rejected event so an audit can see the model asked
// for something it was not allowed.
type validatedPlan struct {
	Fetches  []source.Ref
	Searches []PlannedSearch
	Rejected []PlanRejection
}

// PlanRejection records one request the runtime refused before it reached the
// gateway, and why. It is not a denial (the gateway never saw it) — it is the
// model proposing outside the frame the runtime set: a fetch of a candidate no
// search staged, or a search of an instance the router did not select.
type PlanRejection struct {
	// Ref is set for a rejected fetch; Instance for a rejected search.
	Ref      source.Ref `json:"ref,omitzero"`
	Instance string     `json:"instance,omitempty"`
	Reason   string     `json:"reason"`
}

// Reasons the runtime refuses a planned retrieval before the gateway.
const (
	// RejectUnstagedRef: a fetch named a ref no prior search staged. A candidate
	// is a name, not a right; the resolver fetches only what it staged.
	RejectUnstagedRef = "unstaged_ref"
	// RejectUnroutedInstance: a search named an instance the router did not
	// select for any current need — outside the sources the mandate's needs
	// route to.
	RejectUnroutedInstance = "unrouted_instance"
)

// validatePlan reduces a planner's proposal to the requests the runtime will
// issue. A fetch survives only if its ref matches a staged candidate; a search
// survives only if its instance is one the router selected. It is pure: the
// staged refs and routed instances are the whole frame, and the same inputs
// always yield the same result and the same rejection list in input order.
func validatePlan(plan ResearchPlan, staged []source.Candidate, routes []retrieval.Route) validatedPlan {
	stagedRefs := make(map[source.Ref]bool, len(staged))
	for _, c := range staged {
		stagedRefs[c.Ref] = true
	}
	routed := make(map[string]bool)
	for _, r := range routes {
		for _, id := range r.SourceInstanceIDs {
			routed[id] = true
		}
	}

	out := validatedPlan{}
	for _, ref := range plan.Fetches {
		if stagedRefs[ref] {
			out.Fetches = append(out.Fetches, ref)
			continue
		}
		out.Rejected = append(out.Rejected, PlanRejection{Ref: ref, Reason: RejectUnstagedRef})
	}
	for _, s := range plan.Searches {
		if routed[s.SourceInstanceID] {
			out.Searches = append(out.Searches, s)
			continue
		}
		out.Rejected = append(out.Rejected, PlanRejection{Instance: s.SourceInstanceID, Reason: RejectUnroutedInstance})
	}
	return out
}

// resolverShouldStop reports whether the resolver may stop after a round. It
// stops only on a sufficient verdict AND — while rounds remain — no disconfirming
// need still open: a case is not "sufficient" if it has not yet tried to
// disprove what it believes and could still do so. When no rounds remain the
// bound stops the resolver regardless, so an unattempted disconfirming need
// cannot make it loop forever.
func resolverShouldStop(verdict ResearchVerdict, needs []InformationNeed, roundsRemaining int) bool {
	if verdict != VerdictSufficient {
		return false
	}
	if roundsRemaining > 0 {
		for _, n := range needs {
			if n.Disconfirming && n.Status == NeedOpen {
				return false
			}
		}
	}
	return true
}

// deriveNeeds ensures every open issue has at least one open information need
// to drive retrieval toward it. It is pure and additive: it never closes a need
// and never touches an issue that is answered, resolved, or moot. An issue that
// already has a live need (open or satisfiable-later) gets none; an issue with
// none gets one derived from its question and class. newNeedID mints the
// deterministic id for a derived need, keyed by the issue it serves.
func deriveNeeds(issues []Issue, existing []InformationNeed, newNeedID func(issueID string) string) []InformationNeed {
	served := make(map[string]bool, len(existing))
	for _, n := range existing {
		if n.IssueID == "" {
			continue
		}
		if n.Status == NeedOpen || n.Status == NeedSatisfied || n.Status == NeedUnsatisfiableThisWake {
			served[n.IssueID] = true
		}
	}
	var derived []InformationNeed
	for _, iss := range issues {
		switch iss.State {
		case IssueAnswered, IssueResolved, IssueMoot:
			continue
		}
		if served[iss.ID] {
			continue
		}
		derived = append(derived, InformationNeed{
			ID:              newNeedID(iss.ID),
			MandateID:       iss.MandateID,
			Question:        iss.Question,
			IssueID:         iss.ID,
			RequiredClasses: requiredClassesFor(iss.Class),
			Status:          NeedOpen,
		})
		served[iss.ID] = true
	}
	return derived
}

// --- Built-in resolver compilers ----------------------------------------------

// defaultResearchPlanCompiler is the built-in first-pass prompt: the case
// brief, the sources the router made available this round, and the candidates
// already staged for fetch. A deployment that wants a richer prompt supplies
// its own ResearchPlanCompiler; this one is pure and self-contained so the
// ports have a working default.
type defaultResearchPlanCompiler struct{}

var _ ResearchCompiler = defaultResearchPlanCompiler{}

func (defaultResearchPlanCompiler) Compile(task Task, st State, routes []retrieval.Route, catalog []source.Instance) (shadway.Prompt, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "You are researching a %q case. Choose which staged candidates to fetch and which searches to run.\n", task.Family)
	if task.Goal != "" {
		fmt.Fprintf(&b, "Goal: %s\n", task.Goal)
	}
	if brief := renderCaseBrief(st); brief != "" {
		b.WriteString("\n" + brief)
	}
	if len(catalog) > 0 {
		b.WriteString("\nSources you may search:\n")
		for _, inst := range catalog {
			fmt.Fprintf(&b, "- %s (%s)\n", inst.ID, inst.Kind)
		}
	}
	if len(st.Staging.Candidates) > 0 {
		b.WriteString("\nCandidates you may fetch:\n")
		for _, c := range st.Staging.Candidates {
			fmt.Fprintf(&b, "- %s/%s: %q\n", c.Ref.SourceInstanceID, c.Ref.ExternalID, c.Title)
		}
	}
	return shadway.Prompt{System: b.String()}, nil
}

// defaultResearchSynthesisCompiler is the built-in second-pass prompt: the
// excerpts fetched this round and the open questions they bear on.
type defaultResearchSynthesisCompiler struct{}

var _ ResearchCompiler = defaultResearchSynthesisCompiler{}

func (defaultResearchSynthesisCompiler) Compile(task Task, st State, _ []retrieval.Route, _ []source.Instance) (shadway.Prompt, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "You are synthesizing evidence for a %q case. Record only assertions the fetched text below supports, and cite the span for each.\n", task.Family)
	if brief := renderCaseBrief(st); brief != "" {
		b.WriteString("\n" + brief)
	}
	if len(st.Staging.Excerpts) > 0 {
		b.WriteString("\nFetched this round:\n")
		for _, e := range st.Staging.Excerpts {
			fmt.Fprintf(&b, "- artifact %s:\n%s\n", e.ArtifactID, e.Text)
		}
	}
	return shadway.Prompt{System: b.String()}, nil
}

// buildApplyStaging turns one round's plan and synthesis into the staging the
// EpistemicWriter commits. It mints a deterministic evidence id per span,
// builds a preliminary EvidenceRef for each (the writer fills in the
// runtime-computed quality from the artifact), and links every assertion to the
// spans the synthesizer tied to it — supporting or contradicting by the span's
// role. It is pure: spans are walked in order, assertions look their links up by
// id, and the same inputs always yield the same staging.
func buildApplyStaging(plannerNeeds []InformationNeed, syn Synthesis, newEvidenceID func(idx int) string) EpistemicStaging {
	evidence := make([]shadway.EvidenceRef, 0, len(syn.EvidenceSpans))
	supports := make(map[string][]string)
	contradicts := make(map[string][]string)
	for i, span := range syn.EvidenceSpans {
		id := newEvidenceID(i)
		evidence = append(evidence, shadway.EvidenceRef{
			ID:             id,
			ArtifactID:     span.ArtifactID,
			Locator:        span.Locator,
			Excerpt:        clipRunes(span.Excerpt, shadway.MaxEvidenceExcerptRunes),
			CounterpartyID: span.CounterpartyID,
		})
		if span.AssertionID == "" {
			continue
		}
		if span.Role == EvidenceContradicts {
			contradicts[span.AssertionID] = append(contradicts[span.AssertionID], id)
		} else {
			supports[span.AssertionID] = append(supports[span.AssertionID], id)
		}
	}

	assertions := make([]Assertion, 0, len(syn.Assertions))
	for _, a := range syn.Assertions {
		// The model links evidence by span; the runtime owns the evidence ids, so
		// discard any Supports/Contradicts the model tried to set directly and use
		// only the ids minted here. Status stays unset — the writer computes it.
		a.Supports = supports[a.ID]
		a.Contradicts = contradicts[a.ID]
		a.Status = ""
		assertions = append(assertions, a)
	}

	needs := make([]InformationNeed, 0, len(plannerNeeds)+len(syn.Needs))
	needs = append(needs, plannerNeeds...)
	needs = append(needs, syn.Needs...)

	return EpistemicStaging{
		Assertions: assertions,
		Evidence:   evidence,
		Issues:     syn.Issues,
		Needs:      needs,
	}
}

// clipRunes truncates s to at most max runes. It is display bounding for an
// excerpt, not parsing.
func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// requiredClassesFor maps a claim class to the source classes that could settle
// it, so a derived need routes only to sources that can possibly answer it. It
// mirrors authoritativeClasses: the need requires one of the classes that would
// make the claim authoritative. The result is sorted, so a derived need is
// byte-identical across replays. A class with no mapping (or the empty class)
// requires nothing, so its need routes to every source.
func requiredClassesFor(class ClaimClass) []epistemic.SourceClass {
	auth := authoritativeClasses[class]
	if len(auth) == 0 {
		return nil
	}
	out := make([]epistemic.SourceClass, 0, len(auth))
	for c := range auth {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
