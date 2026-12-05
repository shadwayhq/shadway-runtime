package agent

import (
	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
)

// The requirements layer is the one place where consequence (how bad if wrong)
// and authority (what was delegated) meet. shadway.AssessConsequence reads only
// effect facts; the gateway reads only the signed mandate. Requirements folds
// the two into what this action must satisfy BEFORE it executes: how
// well-grounded its basis must be, whether an adversarial verifier must clear
// it, whether a human must approve it, and the strictest classification of
// context allowed to flow into it.
//
// Everything here is raise-only. A more consequential action needs more; a
// permissive mandate never lowers what consequence demands. And the mandate's
// own approval policy is not re-derived here — the gateway already encoded it
// into a Pause verdict (a RequireApproval action, a spend past the soft
// threshold, a boundary), so a paused decision simply means a human is needed.

// ExecutionRequirements is what an action must satisfy before it may execute,
// derived from its consequence and the gateway's verdict. The zero value
// requires nothing, which is correct for a read.
type ExecutionRequirements struct {
	// MinBasis is the fewest supporting assertions the action must cite. Zero
	// means an action may execute with no epistemic basis (a low-consequence or
	// read action).
	MinBasis int
	// MinStatus is the weakest epistemic status each cited basis assertion may
	// hold. Empty means status is not checked. A high-consequence action demands
	// corroborated or established basis; a moderate one accepts plausible.
	MinStatus EpistemicStatus
	// Verify is true when an adversarial verifier must clear the action before it
	// executes. The verifier narrows only: it can block or escalate an otherwise
	// allowed action, never widen a denied one.
	Verify bool
	// HumanApproval is true when the action must pause for one exact-action
	// approval. It mirrors a gateway Pause and is set for a critical consequence
	// regardless of what the mandate said.
	HumanApproval bool
	// MaxClassification is the most sensitive source classification allowed to
	// flow into this action. An external commitment tightens it, so restricted
	// context cannot leave through an outward-facing action. It is a declared
	// ceiling; the information-flow labels on the action's params enforce it.
	MaxClassification artifact.Classification
}

// Requirements folds an action's assessed consequence and the gateway's verdict
// into its execution requirements. It is pure and total.
func Requirements(c shadway.Consequence, _ shadway.Mandate, d shadway.Decision) ExecutionRequirements {
	req := baseRequirements(c.Level)

	// An external commitment must never carry restricted context out, whatever
	// its consequence level: tighten the ceiling one step below restricted.
	if c.ExternalCommitment && classificationRank(req.MaxClassification) > classificationRank(artifact.ClassificationConfidential) {
		req.MaxClassification = artifact.ClassificationConfidential
	}

	// A gateway Pause already means a human is required — a boundary, a
	// RequireApproval action, or a spend past the mandate's soft threshold. The
	// requirements reflect that rather than re-deriving the mandate's policy.
	if d.Verdict == shadway.Pause {
		req.HumanApproval = true
	}
	return req
}

// baseRequirements is the consequence-only floor, before the gateway verdict is
// folded in. It climbs monotonically with the level.
func baseRequirements(level shadway.ConsequenceLevel) ExecutionRequirements {
	switch level {
	case shadway.ConsequenceCritical:
		return ExecutionRequirements{
			MinBasis: 1, MinStatus: StatusEstablished, Verify: true, HumanApproval: true,
			MaxClassification: artifact.ClassificationInternal,
		}
	case shadway.ConsequenceHigh:
		return ExecutionRequirements{
			MinBasis: 1, MinStatus: StatusCorroborated, Verify: true,
			MaxClassification: artifact.ClassificationInternal,
		}
	case shadway.ConsequenceModerate:
		// A moderate action carries no blanket basis floor: requiring a cited,
		// established assertion for every moderate external write denies ordinary
		// communicative acts (a "are you free Monday?" email asserts nothing to
		// ground). What must be grounded is what the action CLAIMS — enforced
		// per-claim by ValidateNumericClaims, not by the transport's consequence —
		// and the stronger floors on High/Critical stand. Content-aware grounding
		// of non-numeric commitments is the follow-up; see requirements TODO.
		return ExecutionRequirements{
			MaxClassification: artifact.ClassificationConfidential,
		}
	case shadway.ConsequenceLow:
		return ExecutionRequirements{MaxClassification: artifact.ClassificationRestricted}
	default: // ConsequenceNone and any unknown level: a read requires nothing.
		return ExecutionRequirements{MaxClassification: artifact.ClassificationRestricted}
	}
}

// classificationRank orders the four classifications so a ceiling comparison is
// total. An unknown classification ranks as restricted, so a malformed value is
// treated as the most sensitive rather than the least.
func classificationRank(c artifact.Classification) int {
	switch c {
	case artifact.ClassificationPublic:
		return 1
	case artifact.ClassificationInternal:
		return 2
	case artifact.ClassificationConfidential:
		return 3
	default: // ClassificationRestricted and anything unknown.
		return 4
	}
}
