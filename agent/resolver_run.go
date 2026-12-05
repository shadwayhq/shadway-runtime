package agent

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ledger"
	"github.com/shadwayhq/shadway-runtime/retrieval"
	"github.com/shadwayhq/shadway-runtime/source"
)

// stampResolverIdentity puts the task and tenancy identity on a resolver
// sub-prompt's metadata. The research and synthesis compilers build a prompt
// from the case, not the loop's metadata, so unlike the main planning prompt it
// carries no identity by default; a resolver model call is a tenant's compute
// just as the planner's is, so it must be attributable to the same task and org.
func stampResolverIdentity(prompt *shadway.Prompt, task Task, wake, round int) {
	if prompt.Meta == nil {
		prompt.Meta = make(map[string]string, 5)
	}
	prompt.Meta["task_id"] = task.ID
	prompt.Meta["wake"] = strconv.Itoa(wake)
	prompt.Meta["research_round"] = strconv.Itoa(round)
	stampTenancy(prompt.Meta, task)
}

// resolverEnabled reports whether every port the resolver needs is wired. The
// resolver is all-or-nothing: without any one of its ports it cannot run a
// round, so a partial wiring leaves it off rather than half-running.
func (a *Agent) resolverEnabled() bool {
	return a.deps.ResearchPlanner != nil && a.deps.Synthesizer != nil &&
		a.deps.Retriever != nil && a.deps.SourceCatalog != nil &&
		a.deps.EpistemicReader != nil && a.deps.EpistemicWriter != nil
}

// runResolver runs the evidence resolver for one wake when it is enabled. A
// disabled resolver is a no-op, so a run that wires no resolver ports replays
// exactly as before this seam.
func (a *Agent) runResolver(ctx dbos.Context, task Task, state *State, wake int) error {
	if !a.resolverEnabled() {
		return nil
	}
	return a.resolve(ctx, task, state, wake)
}

// loadEpistemic loads the canonical epistemic record into the working set and
// per-wake staging the compiler renders the brief from. It preserves the
// resolver's runtime-side spend tallies, which the reader (backed by Postgres)
// does not know: the reader rebuilds the active ids and summary, but the
// research spend and resolver-round counters live only in state.
func (a *Agent) loadEpistemic(ctx dbos.Context, state *State, taskID string) error {
	if a.deps.EpistemicReader == nil {
		return nil
	}
	loaded, err := dbos.RunAsStep(ctx, func(c context.Context) (loadedEpistemic, error) {
		ws, st, err := a.deps.EpistemicReader.LoadWorkingSet(c, taskID)
		return loadedEpistemic{WorkingSet: ws, Staging: st}, err
	})
	if err != nil {
		return fmt.Errorf("agent: load working set: %w", err)
	}
	ws := loaded.WorkingSet
	ws.ResearchSpentThisWakeNanoUSD = state.Epistemic.ResearchSpentThisWakeNanoUSD
	ws.ResearchSpentTotalNanoUSD = state.Epistemic.ResearchSpentTotalNanoUSD
	ws.ResolverRoundsTotal = state.Epistemic.ResolverRoundsTotal
	state.Epistemic = ws
	state.Staging = loaded.Staging
	return nil
}

// loadedEpistemic carries a reader step's two returns as one serializable value.
type loadedEpistemic struct {
	WorkingSet EpistemicWorkingSet `json:"working_set"`
	Staging    EpistemicStaging    `json:"staging"`
}

// stageProtectedInventory loads the task's masked protected inventory into state
// before the pure compiler renders it. Off unless the port is wired. It runs as a
// step so the minted handles are checkpointed and replay hands back the same
// inventory the model saw, without re-resolving the store — the same discipline
// loadEpistemic follows. It stages references only; no value is disclosed here.
func (a *Agent) stageProtectedInventory(ctx dbos.Context, task Task, state *State) error {
	if a.deps.ProtectedInventory == nil {
		return nil
	}
	refs, err := dbos.RunAsStep(ctx, func(c context.Context) ([]ProtectedRef, error) {
		return a.deps.ProtectedInventory.Inventory(c, task.ID, task.Mandate.Principal)
	})
	if err != nil {
		return fmt.Errorf("agent: stage protected inventory: %w", err)
	}
	state.ProtectedInventory = refs
	return nil
}

// resolve runs the two-pass evidence resolver: rounds of plan → route → gateway
// → retrieve → synthesize → apply, until the case is sufficient or a bound is
// reached. It accumulates the per-wake research spend and the mandate-lifetime
// retrieval tally in state, and it never parks — a denied or exhausted retrieval
// ends the round, it does not suspend the run.
func (a *Agent) resolve(ctx dbos.Context, task Task, state *State, wake int) error {
	// Pre-pass: this wake's research spend starts at zero; staging is rebuilt each
	// round by the reader and this wake's fetches.
	state.Epistemic.ResearchSpentThisWakeNanoUSD = 0
	state.Staging = EpistemicStaging{}

	// Candidates a search stages become fetchable only in a LATER round's plan
	// pass, so they must survive the reader reloading staging at the top of each
	// round. They are not persisted (candidates never become artifacts); this
	// wake-scoped accumulator is their only home.
	var wakeCandidates []source.Candidate
	retrievalsThisWake := 0
	for round := 0; round < a.cfg.MaxResolverRounds; round++ {
		if a.researchBudgetSpent(state) {
			break
		}

		// (a) Load the working set and this round's staging (issues, assertions,
		// needs), then restore the candidates staged by earlier rounds.
		if err := a.loadEpistemic(ctx, state, task.ID); err != nil {
			return err
		}
		state.Staging.Candidates = wakeCandidates

		// Every open issue must have a need pointed at it, so retrieval has a
		// target. Derived needs are additive and persist through this round's Apply.
		derived := deriveNeeds(state.Staging.Issues, state.Staging.Needs, func(issueID string) string {
			return needOpID(task.ID, wake, round, issueID)
		})
		openNeeds := append(openInformationNeeds(state.Staging.Needs), derived...)
		if len(openNeeds) == 0 {
			break
		}

		// (b) Route the open needs to the granted instances that can serve them.
		catalog, err := a.sourceCatalog(ctx, task.ID)
		if err != nil {
			return err
		}
		routes := retrieval.Plan(routingNeeds(openNeeds), catalog)

		// (c) Research-plan pass: what to fetch and search this round.
		planPrompt, err := a.deps.ResearchPlanCompiler.Compile(task, *state, routes, catalog)
		if err != nil {
			return fmt.Errorf("agent: compile research plan (wake %d, round %d): %w", wake, round, err)
		}
		stampResolverIdentity(&planPrompt, task, wake, round)
		plan, err := a.researchPlan(ctx, task, state, planPrompt, wake, round)
		if err != nil {
			return err
		}
		if plan.Truncated {
			break
		}

		// (d) Constrain the proposal to what was staged and routed; record the rest.
		vp := validatePlan(plan, state.Staging.Candidates, routes)
		if len(vp.Rejected) > 0 {
			if err := a.recordResearchRejected(ctx, task.ID, wake, round, vp.Rejected); err != nil {
				return err
			}
		}

		// (e) Issue the allowed retrievals, bounded per round, per wake, and by the
		// research budget. Searches stage candidates for a later round; fetches
		// bring back the artifacts this round synthesizes over.
		instances := instanceIndex(catalog)
		roundRetrievals := 0
		var roundExcerpts []Excerpt
		for _, s := range vp.Searches {
			if roundRetrievals >= a.cfg.MaxRetrievalsPerRound ||
				retrievalsThisWake >= a.cfg.MaxRetrievalsPerWake ||
				a.researchBudgetSpent(state) {
				break
			}
			inst, ok := instances[s.SourceInstanceID]
			if !ok {
				continue
			}
			res, err := a.retrieveSearch(ctx, RetrievalSearch{
				Task: task, Instance: inst, Request: s.Request,
				OperationID: retrievalOpID(task.ID, wake, round, roundRetrievals),
				Budget:      state.retrievalBudget(),
			})
			if err != nil {
				return err
			}
			roundRetrievals++
			retrievalsThisWake++
			if err := a.recordRetrieval(ctx, task.ID, EventRetrievalSearched,
				resolverEventOpID(task.ID, wake, round, fmt.Sprintf("search:%d", roundRetrievals)), res.Record); err != nil {
				return err
			}
			if res.Record.Allowed {
				a.chargeRetrieval(state, res.Record.CostNanoUSD)
				wakeCandidates = appendBounded(wakeCandidates, res.Candidates, MaxStagedCandidates)
				state.Staging.Candidates = wakeCandidates
			}
		}
		for _, ref := range vp.Fetches {
			if roundRetrievals >= a.cfg.MaxRetrievalsPerRound ||
				retrievalsThisWake >= a.cfg.MaxRetrievalsPerWake ||
				a.researchBudgetSpent(state) {
				break
			}
			inst, ok := instances[ref.SourceInstanceID]
			if !ok {
				continue
			}
			res, err := a.retrieveFetch(ctx, RetrievalFetch{
				Task: task, Instance: inst, Ref: ref,
				Options:     source.FetchOptions{WantText: true},
				OperationID: retrievalOpID(task.ID, wake, round, roundRetrievals),
				Budget:      state.retrievalBudget(),
			})
			if err != nil {
				return err
			}
			roundRetrievals++
			retrievalsThisWake++
			if err := a.recordRetrieval(ctx, task.ID, EventRetrievalFetched,
				resolverEventOpID(task.ID, wake, round, fmt.Sprintf("fetch:%d", roundRetrievals)), res.Record); err != nil {
				return err
			}
			if res.Record.Allowed && res.ArtifactID != "" {
				a.chargeRetrieval(state, res.Record.CostNanoUSD)
				if res.Text != "" {
					roundExcerpts = append(roundExcerpts, Excerpt{ArtifactID: res.ArtifactID, Locator: res.Locator, Text: res.Text})
				}
			}
		}

		// (f) Synthesis pass over THIS round's fetched artifacts only, so an
		// assertion can never cite evidence produced after its own synthesis.
		state.Staging.Excerpts = roundExcerpts
		synthPrompt, err := a.deps.ResearchSynthesisCompiler.Compile(task, *state, routes, catalog)
		if err != nil {
			return fmt.Errorf("agent: compile synthesis (wake %d, round %d): %w", wake, round, err)
		}
		stampResolverIdentity(&synthPrompt, task, wake, round)
		syn, err := a.synthesize(ctx, task, state, synthPrompt, wake, round)
		if err != nil {
			return err
		}
		if syn.Truncated {
			break
		}

		// (g) Commit the round: assertions, evidence, issues, needs. The writer
		// resolves each span's quality and computes the status; the model set none.
		applyStaging := buildApplyStaging(append(derived, plan.Needs...), syn, func(i int) string {
			return evidenceOpID(task.ID, wake, round, i)
		})
		ws, err := dbos.RunAsStep(ctx, func(c context.Context) (EpistemicWorkingSet, error) {
			return a.deps.EpistemicWriter.Apply(c, task.ID, applyStaging)
		})
		if err != nil {
			return fmt.Errorf("agent: apply synthesis (wake %d, round %d): %w", wake, round, err)
		}
		spentWake := state.Epistemic.ResearchSpentThisWakeNanoUSD
		spentTotal := state.Epistemic.ResearchSpentTotalNanoUSD
		state.Epistemic = ws
		state.Epistemic.ResearchSpentThisWakeNanoUSD = spentWake
		state.Epistemic.ResearchSpentTotalNanoUSD = spentTotal
		state.Epistemic.ResolverRoundsTotal++

		// Persist the tallies so a crash mid-resolver resumes with the spend and
		// retrieval counts it already incurred.
		if err := voidStep(ctx, func(c context.Context) error {
			return a.deps.Store.SaveState(c, task.ID, *state)
		}); err != nil {
			return fmt.Errorf("agent: save resolver state (wake %d, round %d): %w", wake, round, err)
		}

		roundsRemaining := a.cfg.MaxResolverRounds - round - 1
		if resolverShouldStop(syn.Verdict, applyStaging.Needs, roundsRemaining) {
			break
		}
	}
	return nil
}

// researchPlan runs the research-plan model call as one durable step and
// ledgers its cost. Unlike the planner's plan(), a truncated resolver pass
// simply ends the round — the resolver is best-effort research, not the task's
// decision, so it never backs the whole run off.
func (a *Agent) researchPlan(ctx dbos.Context, task Task, state *State, prompt shadway.Prompt, wake, round int) (ResearchPlan, error) {
	plan, err := dbos.RunAsStep(ctx, func(c context.Context) (ResearchPlan, error) {
		return a.deps.ResearchPlanner.Plan(c, prompt)
	},
		dbos.WithStepName("research_plan"),
		dbos.WithStepMaxRetries(a.cfg.PlanTransientRetries),
		dbos.WithStepBaseInterval(time.Second),
		dbos.WithStepMaxInterval(30*time.Second),
		dbos.WithStepRetryPredicate(retriableInference),
	)
	if err != nil {
		return ResearchPlan{}, fmt.Errorf("agent: research plan (wake %d, round %d): %w", wake, round, err)
	}
	if err := a.recordResearchInference(ctx, task.ID, state, wake, round, "plan", plan.Inference); err != nil {
		return ResearchPlan{}, err
	}
	return plan, nil
}

// synthesize runs the synthesis model call as one durable step and ledgers its
// cost.
func (a *Agent) synthesize(ctx dbos.Context, task Task, state *State, prompt shadway.Prompt, wake, round int) (Synthesis, error) {
	syn, err := dbos.RunAsStep(ctx, func(c context.Context) (Synthesis, error) {
		return a.deps.Synthesizer.Synthesize(c, prompt)
	},
		dbos.WithStepName("research_synthesis"),
		dbos.WithStepMaxRetries(a.cfg.PlanTransientRetries),
		dbos.WithStepBaseInterval(time.Second),
		dbos.WithStepMaxInterval(30*time.Second),
		dbos.WithStepRetryPredicate(retriableInference),
	)
	if err != nil {
		return Synthesis{}, fmt.Errorf("agent: synthesize (wake %d, round %d): %w", wake, round, err)
	}
	if err := a.recordResearchInference(ctx, task.ID, state, wake, round, "synthesis", syn.Inference); err != nil {
		return Synthesis{}, err
	}
	return syn, nil
}

// retrieveSearch runs one search inside a durable step.
func (a *Agent) retrieveSearch(ctx dbos.Context, req RetrievalSearch) (RetrievalSearchResult, error) {
	res, err := dbos.RunAsStep(ctx, func(c context.Context) (RetrievalSearchResult, error) {
		return a.deps.Retriever.Search(c, req)
	})
	if err != nil {
		return RetrievalSearchResult{}, fmt.Errorf("agent: retrieval search: %w", err)
	}
	return res, nil
}

// retrieveFetch runs one fetch inside a durable step.
func (a *Agent) retrieveFetch(ctx dbos.Context, req RetrievalFetch) (RetrievalFetchResult, error) {
	res, err := dbos.RunAsStep(ctx, func(c context.Context) (RetrievalFetchResult, error) {
		return a.deps.Retriever.Fetch(c, req)
	})
	if err != nil {
		return RetrievalFetchResult{}, fmt.Errorf("agent: retrieval fetch: %w", err)
	}
	return res, nil
}

// sourceCatalog loads the task's granted source instances inside a durable step.
func (a *Agent) sourceCatalog(ctx dbos.Context, taskID string) ([]source.Instance, error) {
	catalog, err := dbos.RunAsStep(ctx, func(c context.Context) ([]source.Instance, error) {
		return a.deps.SourceCatalog.Instances(c, taskID)
	})
	if err != nil {
		return nil, fmt.Errorf("agent: load source catalog: %w", err)
	}
	return catalog, nil
}

// recordResearchInference ledgers one resolver model call. It records only —
// the resolver's cost belongs in the audit chain, but its prose and its usage
// stats do not ride in the run's replay history the way the planner's do; the
// case brief already carries what the resolver learned.
func (a *Agent) recordResearchInference(ctx dbos.Context, taskID string, state *State, wake, round int, pass string, usage *shadway.InferenceUsage) error {
	if usage == nil {
		return nil
	}
	if cost := usage.CostNanoUSD; cost != nil && *cost > 0 {
		addResearchSpend(state, *cost)
	}
	ev := Event{
		ID:        researchInferenceOpID(taskID, wake, round, pass),
		Kind:      EventInferenceCompleted,
		Wake:      wake,
		Inference: usage,
	}
	return voidStep(ctx, func(c context.Context) error {
		return a.deps.Recorder.Record(c, taskID, ev)
	})
}

// recordRetrieval ledgers one search or fetch. It records only: the retrieval's
// hashes, counts, and cost belong in the audit chain, never in the run's
// history window, so a verbose search cannot flood the planner's context.
func (a *Agent) recordRetrieval(ctx dbos.Context, taskID string, kind EventKind, opID string, rec ledger.Retrieval) error {
	ev := Event{ID: opID, Kind: kind, Retrieval: &rec}
	return voidStep(ctx, func(c context.Context) error {
		return a.deps.Recorder.Record(c, taskID, ev)
	})
}

// recordResearchRejected ledgers the requests the runtime refused before the
// gateway — a fetch of an unstaged candidate or a search of an unrouted
// instance. It is one event carrying the machine-readable reasons, so an audit
// can see the model asked outside its frame.
func (a *Agent) recordResearchRejected(ctx dbos.Context, taskID string, wake, round int, rejected []PlanRejection) error {
	note := "research plan rejected: "
	for i, r := range rejected {
		if i > 0 {
			note += "; "
		}
		if r.Instance != "" {
			note += r.Reason + " " + r.Instance
		} else {
			note += r.Reason + " " + r.Ref.SourceInstanceID + "/" + r.Ref.ExternalID
		}
	}
	ev := Event{
		ID:   resolverEventOpID(taskID, wake, round, "rejected"),
		Kind: EventLoopNote,
		Wake: wake,
		Loop: &ledger.LoopEvent{Code: "research_rejected", Detail: note},
		Note: note,
	}
	return voidStep(ctx, func(c context.Context) error {
		return a.deps.Recorder.Record(c, taskID, ev)
	})
}

// researchBudgetSpent reports whether this wake or the mandate has reached its
// research spend ceiling. The per-wake ceiling always applies; the per-mandate
// one only when configured.
func (a *Agent) researchBudgetSpent(state *State) bool {
	if state.Epistemic.ResearchSpentThisWakeNanoUSD >= a.cfg.ResolverBudgetPerWakeNanoUSD {
		return true
	}
	if a.cfg.ResolverBudgetPerMandateNanoUSD > 0 &&
		state.Epistemic.ResearchSpentTotalNanoUSD >= a.cfg.ResolverBudgetPerMandateNanoUSD {
		return true
	}
	return false
}

// chargeRetrieval advances the mandate-lifetime retrieval tally and the research
// spend on one allowed retrieval. A negative cost is ignored — cost is a fact
// the retriever accumulated, never anything the model supplied.
func (a *Agent) chargeRetrieval(state *State, costNanoUSD int64) {
	state.RetrievalCount++
	if costNanoUSD > 0 {
		state.RetrievalSpentNanoUSD += costNanoUSD
		addResearchSpend(state, costNanoUSD)
	}
}

func addResearchSpend(state *State, nano int64) {
	if nano <= 0 {
		return
	}
	state.Epistemic.ResearchSpentThisWakeNanoUSD += nano
	state.Epistemic.ResearchSpentTotalNanoUSD += nano
}

func (s *State) retrievalBudget() retrieval.RetrievalState {
	return retrieval.RetrievalState{
		RetrievalCount:        s.RetrievalCount,
		RetrievalSpentNanoUSD: s.RetrievalSpentNanoUSD,
	}
}

// openInformationNeeds returns the needs still to be attempted.
func openInformationNeeds(needs []InformationNeed) []InformationNeed {
	var out []InformationNeed
	for _, n := range needs {
		if n.Status == NeedOpen {
			out = append(out, n)
		}
	}
	return out
}

// routingNeeds projects information needs onto the router's Need view.
func routingNeeds(needs []InformationNeed) []retrieval.Need {
	out := make([]retrieval.Need, 0, len(needs))
	for _, n := range needs {
		out = append(out, retrieval.Need{
			ID:              n.ID,
			Domains:         n.Domains,
			RequiredClasses: n.RequiredClasses,
		})
	}
	return out
}

// instanceIndex indexes a catalog by instance id for lookup while issuing
// retrievals. It is read-only (no iteration order dependence), so it does not
// affect replay determinism.
func instanceIndex(catalog []source.Instance) map[string]source.Instance {
	m := make(map[string]source.Instance, len(catalog))
	for _, inst := range catalog {
		m[inst.ID] = inst
	}
	return m
}

// appendBounded appends more to base, capping the result at max entries so the
// staged candidate set never grows past its bound within a wake.
func appendBounded(base, more []source.Candidate, max int) []source.Candidate {
	for _, c := range more {
		if len(base) >= max {
			break
		}
		base = append(base, c)
	}
	return base
}

func retrievalOpID(taskID string, wake, round, idx int) string {
	return fmt.Sprintf("retrieve:%d:%s:%d:%d:%d", len(taskID), taskID, wake, round, idx)
}

func resolverEventOpID(taskID string, wake, round int, kind string) string {
	return fmt.Sprintf("resolver:%d:%s:%d:%d:%s", len(taskID), taskID, wake, round, kind)
}

func researchInferenceOpID(taskID string, wake, round int, pass string) string {
	return fmt.Sprintf("research_inference:%d:%s:%d:%d:%s", len(taskID), taskID, wake, round, pass)
}

func needOpID(taskID string, wake, round int, issueID string) string {
	return fmt.Sprintf("ned_%d_%s_%d_%d_%s", len(taskID), taskID, wake, round, issueID)
}

func evidenceOpID(taskID string, wake, round, idx int) string {
	return fmt.Sprintf("evd_%d_%s_%d_%d_%d", len(taskID), taskID, wake, round, idx)
}
