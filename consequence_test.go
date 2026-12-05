package shadway

import (
	"slices"
	"testing"
)

func TestAssessConsequence(t *testing.T) {
	spend := func(minor int64) map[string]any {
		return map[string]any{"amount_minor": float64(minor)}
	}
	cases := []struct {
		name           string
		action         Action
		spec           ActionSpec
		wantLevel      ConsequenceLevel
		wantReversible bool
		wantExternal   bool
		wantExposure   int64
	}{
		{
			name:           "a read has no consequence",
			action:         Action{Name: "mailbox.search", Effect: EffectRead},
			wantLevel:      ConsequenceNone,
			wantReversible: true,
		},
		{
			name:           "a private reversible write is low",
			action:         Action{Name: "notes.write", Effect: EffectWrite},
			wantLevel:      ConsequenceLow,
			wantReversible: true,
		},
		{
			name:           "a write to an outside party is a moderate external commitment",
			action:         Action{Name: "email.send", Effect: EffectWrite, Audience: []string{"nelson@example.edu"}},
			wantLevel:      ConsequenceModerate,
			wantReversible: true,
			wantExternal:   true,
		},
		{
			name:           "a non-material spend is moderate",
			action:         Action{Name: "pay.transfer", Effect: EffectWrite, Params: spend(500)},
			spec:           ActionSpec{MaterialAmountMinor: 10000},
			wantLevel:      ConsequenceModerate,
			wantReversible: true,
			wantExposure:   500,
		},
		{
			name:           "a material spend is high",
			action:         Action{Name: "pay.transfer", Effect: EffectWrite, Params: spend(50000)},
			spec:           ActionSpec{MaterialAmountMinor: 10000},
			wantLevel:      ConsequenceHigh,
			wantReversible: true,
			wantExposure:   50000,
		},
		{
			name:           "an irreversible effect is high and not reversible",
			action:         Action{Name: "account.delete", Effect: EffectIrreversible},
			wantLevel:      ConsequenceHigh,
			wantReversible: false,
		},
		{
			name:           "irreversible and external is critical",
			action:         Action{Name: "filing.submit", Effect: EffectIrreversible, Audience: []string{"example.gov"}},
			wantLevel:      ConsequenceCritical,
			wantReversible: false,
			wantExternal:   true,
		},
		{
			name:           "the spec floor raises an otherwise-low write",
			action:         Action{Name: "record.amend", Effect: EffectWrite},
			spec:           ActionSpec{Consequence: ConsequenceHigh},
			wantLevel:      ConsequenceHigh,
			wantReversible: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AssessConsequence(tc.action, tc.spec)
			if got.Level != tc.wantLevel {
				t.Errorf("level = %q, want %q", got.Level, tc.wantLevel)
			}
			if got.Reversible != tc.wantReversible {
				t.Errorf("reversible = %v, want %v", got.Reversible, tc.wantReversible)
			}
			if got.ExternalCommitment != tc.wantExternal {
				t.Errorf("external = %v, want %v", got.ExternalCommitment, tc.wantExternal)
			}
			if got.FinancialExposureMinor != tc.wantExposure {
				t.Errorf("exposure = %d, want %d", got.FinancialExposureMinor, tc.wantExposure)
			}
			if got.Rationale == "" {
				t.Error("rationale should never be empty")
			}
		})
	}
}

// TestAssessConsequenceCopiesImpacts proves the spec's impact tags reach the
// assessment as an independent copy the caller cannot mutate back into the spec.
func TestAssessConsequenceCopiesImpacts(t *testing.T) {
	spec := ActionSpec{Impacts: []string{"credit", "legal_standing"}}
	got := AssessConsequence(Action{Name: "x.y", Effect: EffectWrite}, spec)
	if !slices.Equal(got.Impacts, []string{"credit", "legal_standing"}) {
		t.Fatalf("impacts = %v, want the spec's tags", got.Impacts)
	}
	got.Impacts[0] = "mutated"
	if spec.Impacts[0] != "credit" {
		t.Error("assessment shares the spec's impacts slice")
	}
}
