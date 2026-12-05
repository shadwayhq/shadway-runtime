// Package release is Shadway's controlled-declassification primitive: the gate that
// stands between restricted information an agent holds and an external recipient, and
// lets across only the minimum fact the recipient actually needs.
//
// The problem it solves is general. An agent routinely reads private user context
// (a calendar, an email thread, a balance) and must answer an outside party without
// handing over the underlying data. A phone agent looks up your calendar and says
// "Tuesday at 2 works" — not your whole week. A browser agent reads a confidential
// document and fills one field. A support agent checks the ledger and says "paid on
// the 18th." In every case the raw data stays inside Shadway and only a narrow,
// deliberately authorized fact crosses the confidentiality boundary.
//
// This is distinct from the protected-data plane (passwords, SSNs, payment
// instruments), which travels by alias through the protected-data broker and its
// sink-specific projections. That plane is untouched. This gate governs ORDINARY
// restricted data, the kind the SecurityLabel lattice classifies, and never weakens
// that lattice: a fact does not become releasable because a model was told to keep a
// secret. It becomes releasable because the runtime derived a bounded fact and
// recorded an explicit decision to let that fact — and only that fact — cross.
//
// Three tiers, strongest first:
//  1. Direct: the source is already cleared for the recipient (public, or restricted
//     with the recipient a named reader). Passed through unchanged.
//  2. Projection: a deterministic, typed transform for a known capability and sink
//     (calendar free/busy to a boolean). No model in the loop.
//  3. Derivation: a trusted private inference answers the recipient's question from
//     the restricted source, returning a value the runtime coerces to a bounded
//     shape. A boolean, a number, a date, an enum member, or a short id may cross,
//     because each carries little by construction. Free-form prose never does.
//
// When no tier can produce a safe fact, the gate blocks. It never downgrades
// confidentiality by instructing a model to stay quiet.
package release

import (
	"context"
	"log/slog"
	"slices"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
)

// Outcome is the gate's ruling on a release request.
type Outcome string

const (
	// OutcomeReleased means a fact was cleared to cross to the recipient.
	OutcomeReleased Outcome = "released"
	// OutcomeBlocked means no tier could produce a fact safe to release; nothing
	// crosses.
	OutcomeBlocked Outcome = "blocked"
	// OutcomeDeferred means the source needs a model derivation that the caller asked
	// not to run inline (a latency-bounded caller). A caller that can wait runs the
	// gate again allowing derivation.
	OutcomeDeferred Outcome = "deferred"
)

// Tier records which path produced a release, for the audit record.
type Tier string

const (
	TierDirect     Tier = "direct"
	TierProjection Tier = "projection"
	TierDerivation Tier = "derivation"
)

// Purpose is why a session is looking at restricted data and the exact question it
// must answer for the recipient. It lets the gate derive the minimum fact that
// answers the question rather than releasing the underlying data. Expect declares the
// bounded shape the answer must take; the runtime enforces it.
type Purpose struct {
	Purpose  string `json:"purpose,omitempty"`
	Question string `json:"question,omitempty"`
	Expect   Shape  `json:"expect,omitempty"`
	// Enum is the allowed set when Expect is ShapeEnum. A derived value outside it is
	// not released.
	Enum []string `json:"enum,omitempty"`
}

// Empty reports whether no purpose was declared, so a caller can skip persisting an
// all-zero use.
func (p Purpose) Empty() bool {
	return p.Purpose == "" && p.Question == "" && p.Expect == "" && len(p.Enum) == 0
}

// Request asks the gate to release a fact derived from restricted source data to a
// recipient over a sink. Source and SourceLabels are the raw invocation result and
// its provenance labels; the identifiers are carried through to the audit record.
type Request struct {
	Capability   string
	Source       map[string]any
	SourceLabels map[string]shadway.SecurityLabel
	Audience     []string
	Sink         protecteddata.Sink
	Destination  string
	Purpose      Purpose

	OrgID        string
	Mode         string
	TaskID       string
	OperationID  string
	InvocationID string
}

// Decision is the gate's ruling: the minimal fact cleared to cross, the label that
// fact now carries, and how the ruling was reached.
type Decision struct {
	Outcome Outcome
	// Fact is the released payload, minimal by construction: the directly-releasable
	// fields for a pass-through, or a single derived value under "answer" for a
	// derivation. Empty when nothing was released.
	Fact map[string]any
	// Label is what the released fact carries downstream. A released fact is
	// declassified to the recipient, not made public: it is restricted with the
	// recipient audience as its only readers, so it cannot be re-broadcast wider.
	Label  shadway.SecurityLabel
	Tier   Tier
	Reason string
}

// Deriver answers a purpose's question from restricted source data in a trusted
// private inference. The runtime, not the model, enforces safety: the returned value
// is coerced to the declared bounded shape and rejected if it does not fit, so the
// model cannot widen what crosses by returning prose. sufficient reports whether the
// source actually answered the question; an insufficient answer is not released.
type Deriver interface {
	Derive(ctx context.Context, taskID string, p Purpose, source map[string]any) (value any, sufficient bool, err error)
}

// Projection deterministically derives a releasable fact for a known capability and
// sink, with no model. ok is false when no deterministic projection applies, which
// sends the request to the derivation tier.
type Projection interface {
	Project(capability string, sink protecteddata.Sink, source map[string]any) (fact map[string]any, ok bool)
}

// Recorder durably journals a declassification decision so every fact that crossed a
// confidentiality boundary — and every one that was blocked — is auditable after the
// fact. A nil recorder skips the audit (a test, or a caller that records elsewhere).
type Recorder interface {
	Record(ctx context.Context, req Request, d Decision) error
}

// Gate is the controlled-declassification gate. Construct it with New. Its zero
// dependencies (nil deriver, nil projections) reduce it to the direct tier, which is
// the safe floor: with neither a projection nor a deriver, restricted data blocks.
type Gate struct {
	deriver     Deriver
	projections Projection
	recorder    Recorder
	logger      *slog.Logger
}

// Deps are the gate's collaborators, all optional. Without a Deriver the derivation
// tier is unavailable; without Projections the deterministic tier is; without a
// Recorder decisions are not journaled. The direct tier always works.
type Deps struct {
	Deriver     Deriver
	Projections Projection
	Recorder    Recorder
	Logger      *slog.Logger
}

// New builds the gate.
func New(d Deps) *Gate {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Gate{deriver: d.Deriver, projections: d.Projections, recorder: d.Recorder, logger: logger}
}

// Options tune one release call.
type Options struct {
	// AllowDerivation lets the gate run the model derivation tier. A latency-bounded
	// caller (a synchronous ingress waiting a few seconds) leaves it false and gets
	// OutcomeDeferred when derivation is needed, then hands off to a caller that can
	// wait. The asynchronous delivery path sets it true.
	AllowDerivation bool
}

// Release rules on one request. It tries the tiers strongest-first, records the
// decision, and returns the minimal fact cleared to cross, or a block. An error is
// only an infrastructure failure (a deriver or recorder that failed); a request that
// simply cannot be answered safely returns OutcomeBlocked with no error.
func (g *Gate) Release(ctx context.Context, req Request, opts Options) (Decision, error) {
	d, err := g.decide(ctx, req, opts)
	if err != nil {
		return Decision{}, err
	}
	// A deferral is not a final ruling; do not journal it as one. Every settled
	// decision (released or blocked) is recorded for audit.
	if d.Outcome != OutcomeDeferred && g.recorder != nil {
		if err := g.recorder.Record(ctx, req, d); err != nil {
			// The fact was ruled on correctly; a failed audit write must not release
			// something the record could not capture. Fail closed to a block.
			g.logger.Error("release: record decision failed", "invocation", req.InvocationID, "error", err)
			return Decision{Outcome: OutcomeBlocked, Reason: "audit_unavailable"}, nil
		}
	}
	return d, nil
}

func (g *Gate) decide(ctx context.Context, req Request, opts Options) (Decision, error) {
	// Tier 1a — direct. When every field is already cleared for the recipient, the
	// source is the fact; pass it through unchanged. An empty source is trivially
	// releasable (there is nothing to protect), which the caller reads as "no data".
	if direct, ok := g.directlyReleasable(req); ok {
		return Decision{
			Outcome: OutcomeReleased, Fact: direct, Tier: TierDirect,
			Label: releasedLabel(req.Audience),
		}, nil
	}

	// From here the source contains at least one field the recipient may not receive.
	// No raw field crosses; only a derived fact may.

	// Tier 1b — deterministic projection.
	if g.projections != nil {
		if fact, ok := g.projections.Project(req.Capability, req.Sink, req.Source); ok {
			return Decision{
				Outcome: OutcomeReleased, Fact: fact, Tier: TierProjection,
				Label: releasedLabel(req.Audience),
			}, nil
		}
	}

	// Tier 2 — bounded model derivation. Only a bounded shape may cross; a request
	// with no question, a free-form expected shape, or no deriver cannot be answered
	// safely and blocks.
	if !req.Purpose.Expect.Bounded() || req.Purpose.Question == "" {
		return Decision{Outcome: OutcomeBlocked, Reason: "no_safe_projection"}, nil
	}
	if g.deriver == nil {
		return Decision{Outcome: OutcomeBlocked, Reason: "derivation_unavailable"}, nil
	}
	if !opts.AllowDerivation {
		// The caller cannot wait for an inference; hand the request to one that can.
		return Decision{Outcome: OutcomeDeferred, Reason: "needs_derivation"}, nil
	}

	derivationID := ""
	if req.InvocationID != "" {
		derivationID = "inference:release:" + req.InvocationID
	}
	deriveCtx := admission.WithIdentity(ctx, admission.Identity{
		OrgID: req.OrgID, Mode: req.Mode, OperationID: derivationID,
	})
	value, sufficient, err := g.deriver.Derive(deriveCtx, req.TaskID, req.Purpose, req.Source)
	if err != nil {
		return Decision{}, err
	}
	if !sufficient {
		return Decision{Outcome: OutcomeBlocked, Reason: "not_derivable"}, nil
	}
	coerced, ok := coerce(value, req.Purpose.Expect, req.Purpose.Enum)
	if !ok {
		// The model returned something that does not fit the declared bounded shape.
		// Do not release it: a value that will not coerce is exactly the free-form
		// leak the shape exists to prevent.
		return Decision{Outcome: OutcomeBlocked, Reason: "unbounded_answer"}, nil
	}
	return Decision{
		Outcome: OutcomeReleased, Fact: map[string]any{"answer": coerced}, Tier: TierDerivation,
		Label: releasedLabel(req.Audience),
	}, nil
}

// directlyReleasable returns the source unchanged when every field's label already
// permits the recipient audience. It reports false the moment one field does not, so
// a mixed result (a public field beside a private one) never leaks the public field
// alongside a decision to derive the rest — the whole source goes to derivation.
func (g *Gate) directlyReleasable(req Request) (map[string]any, bool) {
	for key := range req.Source {
		label, ok := req.SourceLabels[key]
		if !ok || !label.AllowsAudience(req.Audience) {
			return nil, false
		}
	}
	return req.Source, true
}

// releasedLabel is the label a declassified fact carries: restricted to the recipient
// audience as its readers, never public. The fact was authorized to reach exactly
// this audience, so it must not be re-broadcast wider.
func releasedLabel(audience []string) shadway.SecurityLabel {
	return shadway.SecurityLabel{
		Integrity:       shadway.IntegrityUntrusted,
		Confidentiality: shadway.ConfidentialityRestricted,
		Readers:         slices.Clone(audience),
	}.Normalized()
}
