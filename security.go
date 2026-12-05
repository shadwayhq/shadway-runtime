package shadway

import (
	"slices"
	"sort"
)

// Integrity is the trust assigned to a value by the runtime. The model never
// authors this value: providers, ingress, verification, and the value resolver
// do. Unknown external data is Untrusted.
type Integrity string

const (
	IntegrityTrusted   Integrity = "trusted"
	IntegrityUntrusted Integrity = "untrusted"
)

// Confidentiality is the broadest audience to which a value may flow.
type Confidentiality string

const (
	ConfidentialityPublic     Confidentiality = "public"
	ConfidentialityPrivate    Confidentiality = "private"
	ConfidentialityRestricted Confidentiality = "restricted"
)

// ProvenanceRef is an immutable pointer to the durable source of a value.
// Kind is a closed deployment vocabulary (claim, event, evidence, user_input,
// verification); Ref is its opaque identifier.
type ProvenanceRef struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// Provenance kinds that establish a fact about the principal — the person the
// agent acts for — from a source the principal controls, and only those. A phone
// number, address, or account detail may be stated to an outside party only when
// it traces to one of these; a value that merely appeared in a counterparty's
// message or a provider result is NOT the principal's to assert.
const (
	// ProvenanceUserInput is a value the user gave the agent directly (an answer
	// to a request for input). This already exists in the deployment vocabulary.
	ProvenanceUserInput = "user_input"
	// ProvenanceMandate is a value the user wrote into the mandate itself.
	ProvenanceMandate = "mandate"
	// ProvenanceProfile is a value from the principal's authenticated account
	// profile or an explicit import the user authorized.
	ProvenanceProfile = "profile"
)

// IsPrincipalTrusted reports whether a provenance reference establishes a fact
// about the principal from a principal-controlled source. It is deliberately a
// closed allowlist: text appearing in evidence, a provider result, or a
// counterparty message is never proof of the principal's own facts.
func IsPrincipalTrusted(p ProvenanceRef) bool {
	switch p.Kind {
	case ProvenanceUserInput, ProvenanceMandate, ProvenanceProfile:
		return true
	default:
		return false
	}
}

// SecurityLabel travels beside a value, never inside its business payload.
// Readers is meaningful for restricted data and names the principals allowed
// to receive it. A derived value joins all input labels.
type SecurityLabel struct {
	Integrity       Integrity       `json:"integrity"`
	Confidentiality Confidentiality `json:"confidentiality"`
	Readers         []string        `json:"readers,omitempty"`
	Sources         []ProvenanceRef `json:"sources,omitempty"`
}

// Normalized returns the fail-closed, deterministic form of a label. Empty
// integrity means untrusted; empty confidentiality means private. Readers and
// sources are sorted and deduplicated so labels remain replay-safe.
func (l SecurityLabel) Normalized() SecurityLabel {
	if l.Integrity != IntegrityTrusted {
		l.Integrity = IntegrityUntrusted
	}
	switch l.Confidentiality {
	case ConfidentialityPublic, ConfidentialityRestricted:
	default:
		l.Confidentiality = ConfidentialityPrivate
	}
	l.Readers = uniqueSorted(l.Readers)
	sort.Slice(l.Sources, func(i, j int) bool {
		if l.Sources[i].Kind == l.Sources[j].Kind {
			return l.Sources[i].Ref < l.Sources[j].Ref
		}
		return l.Sources[i].Kind < l.Sources[j].Kind
	})
	l.Sources = slices.Compact(l.Sources)
	return l
}

// Join combines labels using most-restrictive-wins semantics. Integrity is
// trusted only when both inputs are trusted. Restricted reader sets intersect;
// private data stays private and public data never widens the other operand.
func (l SecurityLabel) Join(other SecurityLabel) SecurityLabel {
	a, b := l.Normalized(), other.Normalized()
	out := SecurityLabel{Integrity: IntegrityTrusted, Confidentiality: ConfidentialityPublic}
	if a.Integrity != IntegrityTrusted || b.Integrity != IntegrityTrusted {
		out.Integrity = IntegrityUntrusted
	}
	out.Confidentiality, out.Readers = joinConfidentiality(a, b)
	out.Sources = append(append([]ProvenanceRef(nil), a.Sources...), b.Sources...)
	return out.Normalized()
}

// AllowsAudience reports whether the label may flow to every named audience
// member. Private values stay inside Shadway (no external audience). Restricted
// values require each recipient to be explicitly present.
func (l SecurityLabel) AllowsAudience(audience []string) bool {
	l = l.Normalized()
	switch l.Confidentiality {
	case ConfidentialityPublic:
		return true
	case ConfidentialityPrivate:
		return len(audience) == 0
	case ConfidentialityRestricted:
		return len(audience) > 0 && allIn(audience, l.Readers)
	default:
		return false
	}
}

// ActionEffect classifies an action's consequence for provenance enforcement.
// The zero value is retained for legacy in-process callers; backend-resolved
// actions always stamp one of the explicit values.
type ActionEffect string

const (
	EffectRead         ActionEffect = "read"
	EffectWrite        ActionEffect = "write"
	EffectIrreversible ActionEffect = "irreversible"
)

// Consequential reports whether untrusted influence must be verified or
// approved before the action executes.
func (e ActionEffect) Consequential() bool {
	return e == EffectWrite || e == EffectIrreversible
}

// SecurityDisposition is the deterministic security ruling for an action.
type SecurityDisposition string

const (
	SecurityClear SecurityDisposition = "clear"
	SecurityPause SecurityDisposition = "pause"
	SecurityDeny  SecurityDisposition = "deny"
)

// EvaluateActionSecurity checks information-flow constraints independently of
// mandate authority. A confidentiality violation is a hard denial; untrusted
// influence on a consequential action is recoverable through exact-action
// approval and therefore pauses.
func EvaluateActionSecurity(a Action) (SecurityDisposition, string) {
	keys := make([]string, 0, len(a.ParamLabels))
	for key := range a.ParamLabels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		label := a.ParamLabels[key].Normalized()
		if !label.AllowsAudience(a.Audience) {
			return SecurityDeny, "security:confidentiality"
		}
		if a.Effect.Consequential() && label.Integrity != IntegrityTrusted {
			return SecurityPause, "security:unverified_input"
		}
	}
	return SecurityClear, ""
}

func joinConfidentiality(a, b SecurityLabel) (Confidentiality, []string) {
	if a.Confidentiality == ConfidentialityPrivate || b.Confidentiality == ConfidentialityPrivate {
		return ConfidentialityPrivate, nil
	}
	if a.Confidentiality == ConfidentialityRestricted && b.Confidentiality == ConfidentialityRestricted {
		var readers []string
		for _, reader := range a.Readers {
			if slices.Contains(b.Readers, reader) {
				readers = append(readers, reader)
			}
		}
		return ConfidentialityRestricted, readers
	}
	if a.Confidentiality == ConfidentialityRestricted {
		return ConfidentialityRestricted, append([]string(nil), a.Readers...)
	}
	if b.Confidentiality == ConfidentialityRestricted {
		return ConfidentialityRestricted, append([]string(nil), b.Readers...)
	}
	return ConfidentialityPublic, nil
}

func uniqueSorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return slices.Compact(out)
}

func allIn(want, have []string) bool {
	for _, value := range want {
		if !slices.Contains(have, value) {
			return false
		}
	}
	return true
}
