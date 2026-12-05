package shadway_test

import (
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func TestSecurityLabelDefaultsAndJoin(t *testing.T) {
	t.Parallel()

	unknown := (shadway.SecurityLabel{}).Normalized()
	if unknown.Integrity != shadway.IntegrityUntrusted || unknown.Confidentiality != shadway.ConfidentialityPrivate {
		t.Fatalf("zero label normalized = %+v, want untrusted/private", unknown)
	}

	a := shadway.SecurityLabel{
		Integrity:       shadway.IntegrityTrusted,
		Confidentiality: shadway.ConfidentialityRestricted,
		Readers:         []string{"supplier", "owner"},
		Sources:         []shadway.ProvenanceRef{{Kind: "event", Ref: "2"}},
	}
	b := shadway.SecurityLabel{
		Integrity:       shadway.IntegrityUntrusted,
		Confidentiality: shadway.ConfidentialityRestricted,
		Readers:         []string{"auditor", "owner"},
		Sources:         []shadway.ProvenanceRef{{Kind: "event", Ref: "1"}},
	}
	got := a.Join(b)
	if got.Integrity != shadway.IntegrityUntrusted || got.Confidentiality != shadway.ConfidentialityRestricted {
		t.Fatalf("join = %+v", got)
	}
	if !reflect.DeepEqual(got.Readers, []string{"owner"}) {
		t.Fatalf("readers = %v, want intersection", got.Readers)
	}
	if got.AllowsAudience([]string{"supplier"}) || !got.AllowsAudience([]string{"owner"}) {
		t.Fatalf("audience enforcement wrong for %+v", got)
	}
}

func TestEvaluateActionSecurity(t *testing.T) {
	t.Parallel()

	untrusted := shadway.SecurityLabel{Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic}
	restricted := shadway.SecurityLabel{
		Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityRestricted,
		Readers: []string{"customer-1"},
	}
	tests := []struct {
		name   string
		action shadway.Action
		want   shadway.SecurityDisposition
	}{
		{name: "untrusted read is safe", action: shadway.Action{Effect: shadway.EffectRead, ParamLabels: map[string]shadway.SecurityLabel{"query": untrusted}}, want: shadway.SecurityClear},
		{name: "untrusted write pauses", action: shadway.Action{Effect: shadway.EffectWrite, ParamLabels: map[string]shadway.SecurityLabel{"body": untrusted}}, want: shadway.SecurityPause},
		{name: "authorized restricted recipient", action: shadway.Action{Effect: shadway.EffectWrite, Audience: []string{"customer-1"}, ParamLabels: map[string]shadway.SecurityLabel{"body": restricted}}, want: shadway.SecurityClear},
		{name: "confidentiality is denied", action: shadway.Action{Effect: shadway.EffectWrite, Audience: []string{"attacker"}, ParamLabels: map[string]shadway.SecurityLabel{"body": restricted}}, want: shadway.SecurityDeny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := shadway.EvaluateActionSecurity(tt.action)
			if got != tt.want {
				t.Fatalf("disposition = %s, want %s", got, tt.want)
			}
		})
	}
}
