package agent

import (
	"context"
	"fmt"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"
)

// RunVerify runs the adversarial verifier for one action's required check. The
// agent loop supplies a wrapper that runs the verifier inside a durable step so a
// replay does not re-invoke it; the operation-invocation authorizer, which is not
// inside a workflow, calls the verifier directly under its own lease. A nil
// RunVerify means no verifier is configured at all, which fails a required check
// closed rather than skipping it.
type RunVerify func(VerifierInput) (shadway.Verification, error)

// applyRequirements is the loop's entry to the shared requirements narrowing. It
// wraps the verifier in a durable step so a recovery replay reuses the recorded
// judgment, then defers to [ApplyRequirements] for the decision itself.
func (a *Agent) applyRequirements(ctx dbos.Context, task Task, state *State, action shadway.Action, decision shadway.Decision, wake, index int) (shadway.Decision, *shadway.Verification, error) {
	var verify RunVerify
	if a.deps.Verifier != nil {
		verify = func(in VerifierInput) (shadway.Verification, error) {
			in.OperationID = fmt.Sprintf("inference:verify:%s:%d:%d", task.ID, wake, index)
			return dbos.RunAsStep(ctx, func(c context.Context) (shadway.Verification, error) {
				return a.deps.Verifier.Verify(c, in)
			})
		}
	}
	return ApplyRequirements(task, state, action, decision, verify)
}

// ApplyRequirements narrows a gateway decision by the action's execution
// requirements. It enforces that a consequential action is grounded (enough
// basis at enough status, and no money figure stated without support), runs the
// adversarial verifier when the consequence requires one, and upgrades an
// allowed action to a human-approval pause when consequence demands it.
//
// It only ever tightens. An already-denied action is returned untouched, and no
// path here turns a denial into an allow — the verifier and the requirements can
// block or pause, never widen. An action the resolver never assessed (nil
// Consequence: the legacy path with no epistemic layer) passes through
// unchanged, so wiring the requirements layer is opt-in with the resolver.
//
// This is the single definition of grounding, verification, and approval the
// runtime enforces. The agent loop reaches it through applyRequirements, and the
// operation-invocation authorizer calls it directly for a live in-call action, so
// a phone call and the loop cannot diverge on what a consequential action
// requires. verify runs the adversarial check; a nil verify means no verifier is
// configured and a required check fails closed.
//
// It returns the narrowed decision and the verifier's judgment to record on the
// event (nil when no verifier ran).
func ApplyRequirements(task Task, state *State, action shadway.Action, decision shadway.Decision, verify RunVerify) (shadway.Decision, *shadway.Verification, error) {
	if decision.Verdict == shadway.Deny {
		return decision, nil, nil
	}
	if action.Consequence == nil {
		if reason, blocked := protectedDisclosurePause(action); blocked {
			return narrow(decision, shadway.Pause, reason), nil, nil
		}
		return decision, nil, nil
	}
	req := Requirements(*action.Consequence, task.Mandate, decision)

	basis := resolveBasis(action.Basis, state.Staging.Assertions)
	if ok, reason := CheckSufficiency(req, basis); !ok {
		return narrow(decision, shadway.Deny, "requirements:"+reason), nil, nil
	}
	if unbacked := ValidateNumericClaims(action, basis, state.Staging.Evidence); len(unbacked) > 0 {
		return narrow(decision, shadway.Deny, "requirements:unbacked_figure"), nil, nil
	}
	// A contact detail about the principal (a phone number, a street address)
	// stated to an outside party must trace to a principal-controlled source, or
	// it escalates to a human rather than going out as a fabricated fact — the
	// PHONE failure from the postmortem. Escalation, not denial: the number is
	// often legitimate but unsourced, and a person can confirm it.
	if unbacked := ValidatePrincipalClaims(action, state, task); len(unbacked) > 0 {
		return narrow(decision, shadway.Pause, "requirements:unbacked_principal_claim"), nil, nil
	}
	// The message judgment the compiler recorded: a confident promise or
	// disclosure pauses for a person; anything less, a failed judgment
	// included, changes nothing (see classify.DecideMessage). This reads the
	// recorded value only — the workflow body never calls a model — and it can
	// only pause, never allow. An action with no judgment (no judge
	// configured, a call, or compiled before judgments existed) is decided as
	// before.
	if action.Judgment != nil {
		if d := classify.DecideMessage(*action.Judgment, classify.DefaultPolicy()); d.Verdict != classify.VerdictRun {
			return narrow(decision, shadway.Pause, "requirements:message_"+d.Rule), nil, nil
		}
	}

	var verification *shadway.Verification
	if req.Verify {
		if verify == nil {
			// A required check that cannot run is not a check that passed.
			return narrow(decision, shadway.Deny, "verifier:unavailable"), nil, nil
		}
		v, err := verify(VerifierInput{
			Task: task, Action: action, Requirements: req, Basis: basis, Evidence: state.Staging.Evidence,
		})
		if err != nil {
			// The verifier could not run to completion; treat that as a block, and
			// record it as one so the audit shows the action was stopped by the
			// verifier rather than silently allowed.
			return narrow(decision, shadway.Deny, "verifier:error"), &shadway.Verification{Verdict: shadway.VerifyBlock, Reason: "error"}, nil
		}
		verification = &v
		switch v.Verdict {
		case shadway.VerifyBlock:
			return narrow(decision, shadway.Deny, "verifier:block"), verification, nil
		case shadway.VerifyEscalate:
			decision = narrow(decision, shadway.Pause, "verifier:escalate")
		}
	}

	if req.HumanApproval && decision.Verdict == shadway.Allow {
		decision = narrow(decision, shadway.Pause, "requirements:human_approval")
	}
	if reason, blocked := protectedDisclosurePause(action); blocked {
		decision = narrow(decision, shadway.Pause, reason)
	}
	return decision, verification, nil
}

// protectedDisclosurePause reports the pause reason a protected disclosure forces
// on an otherwise allowed action. A blocked disclosure outranks a pending one:
// no approval can make a sink able to protect a value it cannot protect, so the
// person must see that limit rather than an approve prompt that would not help.
func protectedDisclosurePause(action shadway.Action) (string, bool) {
	switch {
	case len(action.BlockedProtectedDisclosures) > 0:
		return "requirements:protected_sink_unsupported", true
	case len(action.PendingProtectedDisclosures) > 0:
		return "requirements:protected_disclosure", true
	default:
		return "", false
	}
}

// resolveBasis maps an action's cited assertion ids to the assertions the case
// actually holds this wake. An id the staging does not carry is dropped, so a
// citation the case cannot back contributes nothing to sufficiency — the model
// cannot manufacture basis by naming ids that do not exist.
func resolveBasis(ids []string, staged []Assertion) []Assertion {
	if len(ids) == 0 {
		return nil
	}
	byID := make(map[string]Assertion, len(staged))
	for _, a := range staged {
		byID[a.ID] = a
	}
	out := make([]Assertion, 0, len(ids))
	for _, id := range ids {
		if a, ok := byID[id]; ok {
			out = append(out, a)
		}
	}
	return out
}

// narrow rewrites a decision to a tighter verdict with a requirements reason,
// preserving the mandate version and rule so the ledger still points at the
// clause the gateway matched.
func narrow(d shadway.Decision, verdict shadway.Verdict, reason string) shadway.Decision {
	d.Verdict = verdict
	d.Reason = reason
	return d
}
