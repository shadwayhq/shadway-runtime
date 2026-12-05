package operation

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Commit verdict results and the lines the agent speaks for each. A commit gated
// mid-call returns synchronously, so the verdict and its spoken line ride the HTTP
// response the function webhook returns to the provider.
const (
	CommitApproved = "approved"
	CommitDeclined = "declined"
	CommitPending  = "pending"

	sayDeclined = "I'm not able to agree to that on this call."
	sayPending  = "I need a moment to confirm that."
)

// commitApprovalHold is how long a pending commitment waits for a parent decision
// before it expires. It is far shorter than a call, so a hold that lapses ends the
// commitment rather than stalling the call.
const commitApprovalHold = 90 * time.Second

// CommitBounds is the commitment authority the runtime stamped on the operation at
// claim, read from operations.bounds under the "commit" key. It gates commitments
// before the guard even runs: an operation whose mandate allows no binding
// commitment declines every one, and one over the per-commitment ceiling declines
// that commitment.
type CommitBounds struct {
	MayCommit      bool  `json:"may_commit"`
	MaxCommitMinor int64 `json:"max_commit_minor"`
}

// CommitRequest is one commitment an in-call agent proposes through the commit
// function. Summary is the agent's own account of what it is about to commit to,
// recorded as the effect's reason; it is untrusted narration, not authority.
type CommitRequest struct {
	ToolCallID  string
	Kind        string
	Summary     string
	AmountMinor int64
	Spec        shadway.ActionSpec
	Params      map[string]any
	Audience    []string
}

// CommitVerdict is the synchronous answer the function webhook returns to the
// provider: the result the agent acts on and the line it speaks.
type CommitVerdict struct {
	Result string
	Say    string
}

// Commit gates one mid-call commitment through the deterministic guard and records
// it as an effect, idempotently on the tool-call id. It never dispatches anything:
// authorization is not application. An allow authorizes the effect (the agent may
// state the commitment); a deny records a denial; a pause opens a commitment need
// with a short hold while the call stays live, so the parent can rule before the
// hold lapses. A redelivered call returns the verdict already recorded. The gate
// fails closed: an unknown, finished, or unauthorized operation declines.
func (s *Service) Commit(ctx context.Context, operationID string, req CommitRequest) (CommitVerdict, error) {
	if s.effectGuard == nil {
		return CommitVerdict{Result: CommitDeclined, Say: sayDeclined}, nil
	}
	for attempt := 0; ; attempt++ {
		op, err := s.store.GetOperation(ctx, operationID)
		if errors.Is(err, storage.ErrNotFound) {
			return CommitVerdict{Result: CommitDeclined, Say: sayDeclined}, nil
		}
		if err != nil {
			return CommitVerdict{}, err
		}
		if op.Status != storage.OpRunning {
			return CommitVerdict{Result: CommitDeclined, Say: sayDeclined}, nil
		}
		bounds := commitBoundsOf(op)
		if !bounds.MayCommit || (bounds.MaxCommitMinor > 0 && req.AmountMinor > bounds.MaxCommitMinor) {
			return CommitVerdict{Result: CommitDeclined, Say: sayDeclined}, nil
		}

		dec := s.effectGuard.Assess(ctx, op, effectProposalFor(req))
		if !dec.DeferUntil.IsZero() {
			// A rule holds the commitment until later; on a live call that is
			// a decline for now.
			return CommitVerdict{Result: CommitDeclined, Say: sayDeclined}, nil
		}
		claim := commitClaimFor(req, dec, s.clock.Now().UTC())
		eff, _, err := s.store.RecordCommitEffect(ctx, operationID, storage.OpFence{Version: ptrInt64(op.StateVersion)}, claim)
		if errors.Is(err, storage.ErrVersionConflict) && attempt < s.maxRetries {
			continue
		}
		if err != nil {
			return CommitVerdict{}, err
		}
		return verdictFor(eff.GuardVerdict), nil
	}
}

// effectProposalFor builds the guard proposal for a proposed commitment. The commit
// spec's effect and audience set its consequence; the amount reserves spend.
func effectProposalFor(req CommitRequest) EffectProposal {
	return EffectProposal{
		Kind: req.Kind, Spec: req.Spec, ActionParams: req.Params, Audience: req.Audience,
		Reason: req.Summary, AmountMinor: req.AmountMinor,
	}
}

// commitClaimFor projects a guard decision onto the commit effect to record: an
// allow authorizes and reserves, a pause claims, reserves, and opens a commitment
// need on a short hold, a deny records a denial and reserves nothing.
func commitClaimFor(req CommitRequest, dec EffectDecision, now time.Time) storage.CommitClaim {
	claim := storage.CommitClaim{
		Kind: req.Kind, Consequence: marshalConsequence(dec.Consequence), AmountMinor: req.AmountMinor,
		GuardVerdict: dec.Verdict.String(), GuardReason: dec.Reason,
		AuthorityVersion: dec.AuthorityVersion, IdempotencyKey: req.ToolCallID,
		Event: storage.OpEventWrite{Kind: "effect.claimed", Data: effectData(req.Kind, "")},
	}
	switch dec.Verdict {
	case shadway.Allow:
		claim.Status = storage.EffectAuthorized
		claim.Reserve = true
	case shadway.Pause:
		claim.Status = storage.EffectClaimed
		claim.Reserve = true
		expires := now.Add(commitApprovalHold)
		claim.Need = &storage.CommitNeed{
			NeedID: ids.New("ned"), ActionDigest: req.ToolCallID,
			Question: req.Summary, ExpiresAt: &expires,
		}
	default:
		claim.Status = storage.EffectDenied
	}
	return claim
}

// verdictFor maps a recorded effect's guard verdict to the synchronous answer. It
// reads the stored verdict, not a freshly computed one, so a redelivered call and
// the first delivery answer identically.
func verdictFor(guardVerdict string) CommitVerdict {
	switch guardVerdict {
	case shadway.Allow.String():
		return CommitVerdict{Result: CommitApproved}
	case shadway.Pause.String():
		return CommitVerdict{Result: CommitPending, Say: sayPending}
	default:
		return CommitVerdict{Result: CommitDeclined, Say: sayDeclined}
	}
}

// commitBoundsOf extracts the commit authority from an operation's runtime bounds.
// Absent bounds mean no commitment is authorized, which declines every commit.
func commitBoundsOf(op storage.Operation) CommitBounds {
	var env struct {
		Commit CommitBounds `json:"commit"`
	}
	if len(op.Bounds) > 0 {
		_ = json.Unmarshal(op.Bounds, &env)
	}
	return env.Commit
}

func marshalConsequence(c shadway.Consequence) []byte {
	b, _ := json.Marshal(c)
	return b
}

func ptrInt64(v int64) *int64 { return &v }
