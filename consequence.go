package shadway

import "slices"

// Consequence describes the effect of an action being wrong: how much is at
// stake, whether it can be undone, and whether it commits the principal to an
// outside party. It is facts about the EFFECT, never about what the mandate
// authorized. Two mandates running the same action face the same consequence;
// whether a human must approve it is a separate question the mandate answers
// (see the agent package's Requirements). Keeping the two apart is the point —
// "how bad if this is wrong" and "what did this principal delegate" must not be
// conflated, or a permissive mandate would look like a harmless action.
//
// The model never authors a Consequence. AssessConsequence derives it from the
// action and its registered spec, and the runtime carries it beside the action.

// ConsequenceLevel ranks how consequential an action is, none (a read that
// changes nothing) through critical (irreversible and externally binding).
type ConsequenceLevel string

// Consequence levels, least to most severe. Ordering matters: the assessment
// takes the maximum of several signals, and the requirements policy escalates
// as the level rises.
const (
	// ConsequenceNone: nothing in the world changes (a read).
	ConsequenceNone ConsequenceLevel = "none"
	// ConsequenceLow: a reversible change with no outside audience and no money.
	ConsequenceLow ConsequenceLevel = "low"
	// ConsequenceModerate: reversible but visible to an outside party, or moving
	// a non-material amount of money.
	ConsequenceModerate ConsequenceLevel = "moderate"
	// ConsequenceHigh: hard to reverse, moving a material amount, or committing
	// the principal to an outside party.
	ConsequenceHigh ConsequenceLevel = "high"
	// ConsequenceCritical: irreversible AND externally binding — the effect
	// cannot be taken back and an outside party is now relying on it.
	ConsequenceCritical ConsequenceLevel = "critical"
)

var consequenceRank = map[ConsequenceLevel]int{
	ConsequenceNone: 1, ConsequenceLow: 2, ConsequenceModerate: 3, ConsequenceHigh: 4, ConsequenceCritical: 5,
}

// Valid reports whether c is a known level.
func (c ConsequenceLevel) Valid() bool { return consequenceRank[c] != 0 }

// AtLeast reports whether c is as severe as other. An unknown level ranks as
// none, so a malformed value never clears a threshold it should not.
func (c ConsequenceLevel) AtLeast(other ConsequenceLevel) bool {
	return consequenceRank[c] >= consequenceRank[other]
}

// raiseTo returns the more severe of c and floor, so the assessment only ever
// climbs as it folds in a new signal.
func (c ConsequenceLevel) raiseTo(floor ConsequenceLevel) ConsequenceLevel {
	if consequenceRank[floor] > consequenceRank[c] {
		return floor
	}
	return c
}

// Consequence is the assessed effect of an action. Level is the headline; the
// rest are the facts it was computed from, carried so the requirements policy
// and the ledger can read them without re-deriving.
type Consequence struct {
	Level ConsequenceLevel `json:"level"`
	// Reversible is false when the effect cannot be undone once it lands.
	Reversible bool `json:"reversible"`
	// FinancialExposureMinor is the money the action moves, in minor units, read
	// from its conventional amount_minor param. Zero for an action that moves no
	// money.
	FinancialExposureMinor int64 `json:"financial_exposure_minor,omitempty"`
	// ExternalCommitment is true when the action reaches an outside party — a
	// message sent, a form filed, a payment made — so being wrong is not a
	// private matter the principal can quietly correct.
	ExternalCommitment bool `json:"external_commitment,omitempty"`
	// Impacts are the spec's declared tags for what the action touches when it
	// goes wrong (e.g. "credit", "legal_standing"). Data for the policy and the
	// ledger, never parsed.
	Impacts []string `json:"impacts,omitempty"`
	// Rationale is a stable, machine-greppable account of which signals set the
	// level, for the ledger. Not prose, never a policy input.
	Rationale string `json:"rationale,omitempty"`
}

// AssessConsequence derives the consequence of a proposed action from its
// effect, its external audience, the money it declares, and its registered
// spec. It is pure and total, and it reads no mandate policy: a mandate's
// approval rules and spend caps are the requirements layer's concern, not this
// one.
//
// The level is the maximum of every signal: the effect's baseline, a floor for
// reaching an outside party, a floor for moving money (higher when the amount
// is material by the spec's own threshold), and the spec author's declared
// floor. Irreversible and externally committing together is critical.
func AssessConsequence(a Action, spec ActionSpec) Consequence {
	c := Consequence{Reversible: a.Effect != EffectIrreversible}

	switch a.Effect {
	case EffectRead:
		c.Level = ConsequenceNone
	case EffectIrreversible:
		c.Level = ConsequenceHigh
	default:
		// EffectWrite and the empty (legacy) effect are treated as a reversible
		// mutation: low on their own, raised by the signals below.
		c.Level = ConsequenceLow
	}

	reasons := []string{"effect=" + effectTag(a.Effect)}

	if len(a.Audience) > 0 {
		c.ExternalCommitment = true
		c.Level = c.Level.raiseTo(ConsequenceModerate)
		reasons = append(reasons, "external")
	}

	if amount, ok := actionAmountMinor(a); ok && amount > 0 {
		c.FinancialExposureMinor = amount
		if spec.MaterialAmountMinor > 0 && amount >= spec.MaterialAmountMinor {
			c.Level = c.Level.raiseTo(ConsequenceHigh)
			reasons = append(reasons, "material_spend")
		} else {
			c.Level = c.Level.raiseTo(ConsequenceModerate)
			reasons = append(reasons, "spend")
		}
	}

	if spec.Consequence.Valid() {
		c.Level = c.Level.raiseTo(spec.Consequence)
		reasons = append(reasons, "spec_floor="+string(spec.Consequence))
	}

	// The one combination that outranks every single signal: an effect that
	// cannot be undone and that an outside party is now relying on.
	if !c.Reversible && c.ExternalCommitment {
		c.Level = c.Level.raiseTo(ConsequenceCritical)
		reasons = append(reasons, "irreversible_external")
	}

	c.Impacts = slices.Clone(spec.Impacts)
	c.Rationale = joinReasons(reasons)
	return c
}

// actionAmountMinor reads the action's conventional amount_minor spend param.
// It mirrors the gateway's reading so consequence and authority agree on what
// an action spends; a missing or malformed amount reads as absent, never as a
// fabricated charge.
func actionAmountMinor(a Action) (int64, bool) {
	raw, ok := a.Params["amount_minor"]
	if !ok {
		return 0, false
	}
	f, ok := asNumber(raw)
	if !ok || f < 0 || f != float64(int64(f)) {
		return 0, false
	}
	return int64(f), true
}

func effectTag(e ActionEffect) string {
	if e == "" {
		return "unspecified"
	}
	return string(e)
}

func joinReasons(reasons []string) string {
	out := ""
	for i, r := range reasons {
		if i > 0 {
			out += ";"
		}
		out += r
	}
	return out
}
