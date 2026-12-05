package shadway

// Verification is the adversarial verifier's recorded judgment of one action:
// the last check before a high-consequence action executes. An independent
// model pass looks only for a reason the action should NOT go out, after the
// gateway has already authorized it and the deterministic sufficiency and
// numeric checks have already passed.
//
// The type lives in the core package, not agent, for one reason: the ledger
// records the judgment on the execution entry, and the ledger cannot import
// agent without a cycle. The port that produces it — the Verifier interface and
// its input — stays in agent, where the assertions and requirements it judges
// against live.
//
// The verdict narrows only. It can turn an Allow into a block or an escalate; it
// can never widen a denial into an allow. That invariant is enforced by the
// requirements layer that calls the verifier, not by this type.

// VerifyVerdict is the verifier's ruling.
type VerifyVerdict string

// Verify verdicts.
const (
	// VerifyPass: the action follows from its basis; let the gateway's verdict
	// stand.
	VerifyPass VerifyVerdict = "pass"
	// VerifyBlock: the action overreaches its evidence or misstates it; deny it.
	VerifyBlock VerifyVerdict = "block"
	// VerifyEscalate: the verifier is not sure; a human should look. It upgrades
	// the action to a pause rather than denying it outright.
	VerifyEscalate VerifyVerdict = "escalate"
)

// Verification is the verifier's recorded judgment of one action.
type Verification struct {
	Verdict VerifyVerdict `json:"verdict"`
	// Reason is a short, machine-greppable account of the ruling for the ledger,
	// never prose that could be mistaken for authority.
	Reason string `json:"reason,omitempty"`
	// Inference is the verifier's account of its model call, recorded by the loop
	// as its own event. Nil from a verifier that does not meter.
	Inference *InferenceUsage `json:"inference,omitempty"`
}
