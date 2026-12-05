package agent

import (
	"strconv"

	"github.com/shadwayhq/shadway-runtime/epistemic"
)

// Complexity signal keys. A compiler stamps these into [shadway.Prompt.Meta]
// so the planner — and, in a scenario harness, a scripted model keyed on Meta —
// can read the shape of the case without re-deriving it from the brief: how many
// questions are still open, how much of the picture is disputed or unbacked, how
// hard the runtime has already worked to ground it, and how consequential the
// run has become. Every value is a decimal count except the consequence level,
// which is the [shadway.ConsequenceLevel] string.
//
// A signal is emitted only when it is non-zero (or, for the consequence level,
// when at least one action has been assessed), so a task with no epistemic state
// carries no signal keys at all. Absence therefore reads as zero — the same
// convention the loop already uses for input_provided.
const (
	// SignalIssuesOpen is the count of tracked issues still at "open" — a
	// question the case has not yet put to anyone.
	SignalIssuesOpen = "signal.issues_open"
	// SignalIssuesAwaiting is the count of issues put to a counterparty and
	// still waiting on a reply.
	SignalIssuesAwaiting = "signal.issues_awaiting"
	// SignalAssertionsDisputed is the count of assertions the runtime marked
	// disputed: authoritative support AND an authoritative contradiction.
	SignalAssertionsDisputed = "signal.assertions_disputed"
	// SignalAssertionsContradicted is the count of assertions an authoritative
	// source contradicts with nothing authoritative behind them.
	SignalAssertionsContradicted = "signal.assertions_contradicted"
	// SignalAssertionsUnsupported is the count of assertions with no supporting
	// evidence at all — a claim the model made and never grounded.
	SignalAssertionsUnsupported = "signal.assertions_unsupported"
	// SignalEvidenceCount is how many pieces of located evidence the working set
	// carries.
	SignalEvidenceCount = "signal.evidence_count"
	// SignalEvidenceStale is how many of those the runtime judged out of date
	// for the claim they back.
	SignalEvidenceStale = "signal.evidence_stale"
	// SignalIndependentSources is the count of distinct origin groups among the
	// evidence — the number of genuinely independent sources, not the raw
	// evidence count (two emails from one person are one source).
	SignalIndependentSources = "signal.independent_sources"
	// SignalCounterparties is how many counterparties the case is tracking.
	SignalCounterparties = "signal.counterparties"
	// SignalResolverRounds is the lifetime count of resolver rounds the runtime
	// has spent grounding this mandate.
	SignalResolverRounds = "signal.resolver_rounds"
	// SignalMaxConsequence is the highest consequence level any action assessed
	// this run reached — how far into consequential territory the run has gone.
	SignalMaxConsequence = "signal.max_consequence"
	// SignalPlanFailures is the current run of wakes whose planning could not
	// produce a usable plan within its budget.
	SignalPlanFailures = "signal.plan_failures"
)

// Signals derives the complexity signals for a wake from durable state alone,
// so it is pure and safe to call inside the workflow body. It reads the per-wake
// working set the reader staged (issues, assertions, evidence), the durable
// resolver tallies, the counterparty list, and the consequence stamped onto each
// executed action in history. It returns only the signals worth carrying: a key
// is present exactly when its value is non-zero, so the result is empty for a
// task with no epistemic state and the compiler can merge it into Meta without
// disturbing a task that has none.
func Signals(st State) map[string]string {
	out := make(map[string]string)

	var issuesOpen, issuesAwaiting int
	for _, iss := range st.Staging.Issues {
		switch iss.State {
		case IssueOpen:
			issuesOpen++
		case IssueAwaitingResponse:
			issuesAwaiting++
		}
	}

	var disputed, contradicted, unsupported int
	for _, a := range st.Staging.Assertions {
		switch a.Status {
		case StatusDisputed:
			disputed++
		case StatusContradicted:
			contradicted++
		case StatusUnsupported:
			unsupported++
		}
	}

	var stale int
	origins := make(map[string]struct{})
	for _, e := range st.Staging.Evidence {
		if e.Quality.Freshness == epistemic.FreshnessStale {
			stale++
		}
		if e.OriginGroup != "" {
			origins[e.OriginGroup] = struct{}{}
		}
	}

	// Max consequence over the run: the strongest level the runtime stamped onto
	// any executed action. A nil Consequence is an action from before slice 9's
	// stamping or one the resolver never assessed; skip it rather than counting
	// it as "none".
	maxConsequence := st.Trimmed.MaxConsequence
	for _, ev := range st.History {
		if ev.Consequence == nil {
			continue
		}
		if ev.Consequence.Level.AtLeast(maxConsequence) {
			maxConsequence = ev.Consequence.Level
		}
	}

	putCount(out, SignalIssuesOpen, issuesOpen)
	putCount(out, SignalIssuesAwaiting, issuesAwaiting)
	putCount(out, SignalAssertionsDisputed, disputed)
	putCount(out, SignalAssertionsContradicted, contradicted)
	putCount(out, SignalAssertionsUnsupported, unsupported)
	putCount(out, SignalEvidenceCount, len(st.Staging.Evidence))
	putCount(out, SignalEvidenceStale, stale)
	putCount(out, SignalIndependentSources, len(origins))
	putCount(out, SignalCounterparties, len(st.Counterparties))
	putCount(out, SignalResolverRounds, st.Epistemic.ResolverRoundsTotal)
	putCount(out, SignalPlanFailures, st.PlanFailures)
	if maxConsequence != "" {
		out[SignalMaxConsequence] = string(maxConsequence)
	}
	return out
}

// putCount records a count signal only when it is non-zero, so an empty case
// contributes no Meta keys and absence reads as zero.
func putCount(m map[string]string, key string, n int) {
	if n > 0 {
		m[key] = strconv.Itoa(n)
	}
}
