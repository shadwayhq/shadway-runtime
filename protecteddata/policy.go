package protecteddata

import "slices"

// ProtectedParam is the handling sidecar a capability author attaches to a
// [shadway.ParamSpec]. It does not change the parameter's wire shape. A
// protected param is still a JSON string on the wire that carries an [Alias]. It
// only declares that the string names a protected value and states the
// projection the action needs. Keeping this off [shadway.ParamType] keeps that
// type's one-to-one mapping to JSON Schema primitives.
type ProtectedParam struct {
	// Kind names what the value is, so the proxy can check the alias resolves to
	// a matching value and the broker can apply the right default policy.
	Kind Kind `json:"kind"`
	// Projection is the derived form the action needs at its sink. An action that
	// verifies identity asks for last4. One that fills a portal field that truly
	// needs the whole id asks for full, and takes on the tighter consent policy
	// that full disclosure carries.
	Projection Projection `json:"projection"`
}

// Validate reports whether the sidecar is well formed. A vocabulary calls it at
// build time, so a malformed protected param is an authoring error caught at
// construction, not a runtime surprise.
func (p ProtectedParam) Validate() error {
	if !p.Kind.valid() {
		return &InvalidError{What: "kind", Value: string(p.Kind)}
	}
	if !projectionAllowed(p.Kind, p.Projection) {
		return &InvalidError{What: "projection", Value: string(p.Projection)}
	}
	return nil
}

// ProtectedPolicy is the default handling for a kind: how much the model may
// hold and which projections are legitimate at all. It is separate from
// [shadway.SecurityLabel]. That lattice governs which downstream reader may
// receive a value; this governs whether the model may hold one. A per-slot
// override may tighten these defaults but never loosen them.
type ProtectedPolicy struct {
	Kind     Kind         `json:"kind"`
	Class    DataClass    `json:"class"`
	Exposure Exposure     `json:"exposure"`
	Allowed  []Projection `json:"allowed_projections"`
}

// DefaultPolicy returns the built-in policy for a kind. Unknown kinds fail
// closed to the most restrictive posture: execution-only, no projection.
func DefaultPolicy(k Kind) ProtectedPolicy {
	switch k {
	case KindSSN:
		return ProtectedPolicy{k, ClassSensitive, ExposureExecutionOnly, []Projection{ProjectionFull, ProjectionLast4, ProjectionExists}}
	case KindGovID:
		return ProtectedPolicy{k, ClassSensitive, ExposureExecutionOnly, []Projection{ProjectionFull, ProjectionLast4, ProjectionExpiry, ProjectionIssuer, ProjectionExists}}
	case KindDOB:
		return ProtectedPolicy{k, ClassSensitive, ExposureMasked, []Projection{ProjectionAgeGTE, ProjectionExists}}
	case KindInsuranceMemberID:
		return ProtectedPolicy{k, ClassSensitive, ExposureMasked, []Projection{ProjectionFull, ProjectionLast4, ProjectionExists}}
	case KindAccountNumber:
		return ProtectedPolicy{k, ClassSensitive, ExposureMasked, []Projection{ProjectionFull, ProjectionLast4, ProjectionExists}}
	case KindPassword:
		return ProtectedPolicy{k, ClassSecret, ExposureExecutionOnly, []Projection{ProjectionFull}}
	case KindOTP:
		return ProtectedPolicy{k, ClassSecret, ExposureExecutionOnly, []Projection{ProjectionFull}}
	case KindDocument:
		return ProtectedPolicy{k, ClassSensitive, ExposureAliasOnly, []Projection{ProjectionFull, ProjectionExpiry, ProjectionIssuer, ProjectionExists}}
	case KindPaymentInstrument:
		return ProtectedPolicy{k, ClassPayment, ExposureMasked, []Projection{ProjectionFull, ProjectionLast4}}
	default:
		return ProtectedPolicy{k, ClassSecret, ExposureExecutionOnly, nil}
	}
}

// ProjectionAllowed reports whether a kind admits a projection at all, per its
// default policy. It is the exported form of the internal check, for callers
// outside this package that validate a projection against a kind before recording
// policy or building an intent.
func ProjectionAllowed(k Kind, p Projection) bool { return projectionAllowed(k, p) }

// projectionAllowed reports whether a kind admits a projection at all, per its
// default policy.
func projectionAllowed(k Kind, p Projection) bool {
	return slices.Contains(DefaultPolicy(k).Allowed, p)
}

// InvalidError reports a malformed protected-data value (a bad kind, projection,
// or alias) found at construction or validation time. It is its own type so
// callers can match it with errors.As.
type InvalidError struct {
	What  string
	Value string
}

func (e *InvalidError) Error() string {
	return "protecteddata: invalid " + e.What + " " + `"` + e.Value + `"`
}

// ProtectedAliasList is the handling sidecar for a parameter that carries a list
// of aliases instead of one value. It fits a capability that hands a bounded set
// of protected values to a delegated agent, such as a voice call: the list may
// name values of several kinds, so no single kind or projection can be declared
// at authoring time. The sink decides the projection for each alias through
// [SinkProjection], which a capability author cannot widen.
type ProtectedAliasList struct {
	// Sink is where the values go. It fixes both the projection policy and the
	// canonical destination form for every alias in the list.
	Sink Sink `json:"sink"`
}

// Validate reports whether the sidecar is well formed. A vocabulary calls it at
// build time, so a malformed sidecar is an authoring error caught at
// construction.
func (l ProtectedAliasList) Validate() error {
	if !l.Sink.valid() {
		return &InvalidError{What: "sink", Value: string(l.Sink)}
	}
	return nil
}

// SinkProjection returns the projection a sink may carry for a kind, and whether
// it may carry the kind at all. It applies only to an alias-list param, where
// the sink rather than the capability author decides. It returns the narrowest
// projection that still identifies the value, so a sink that can prove identity
// with last4 never receives the whole secret.
//
// [SinkPhoneCounterparty] is limited to last4 and exists. A value whose only
// legal projection is full, such as a password or an OTP, cannot be disclosed
// over voice at all: the vendor gives Shadway no way to suppress DTMF capture or
// call recording, so the whole secret would land in a recording outside
// Shadway's control. That case reports false, and the runtime pauses to a person
// instead of disclosing.
//
// The other sinks declare their projection per param through [ProtectedParam]
// and report false here, since no list-shaped param targets them.
func SinkProjection(s Sink, k Kind) (Projection, bool) {
	if s != SinkPhoneCounterparty {
		return "", false
	}
	for _, p := range []Projection{ProjectionLast4, ProjectionExists} {
		if projectionAllowed(k, p) {
			return p, true
		}
	}
	return "", false
}
