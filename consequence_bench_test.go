package shadway

import "testing"

// BenchmarkAssessConsequence measures the pure consequence assessment every
// proposed action passes through before the requirements layer.
func BenchmarkAssessConsequence(b *testing.B) {
	cases := []struct {
		name   string
		action Action
		spec   ActionSpec
	}{
		{name: "read", action: Action{Name: "mailbox.search", Effect: EffectRead}},
		{name: "external write", action: Action{Name: "email.send", Effect: EffectWrite, Audience: []string{"a@example.com"}}},
		{
			name:   "material spend with impacts",
			action: Action{Name: "pay.transfer", Effect: EffectWrite, Params: map[string]any{"amount_minor": float64(50000)}},
			spec:   ActionSpec{MaterialAmountMinor: 10000, Consequence: ConsequenceHigh, Impacts: []string{"money", "vendor"}},
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = AssessConsequence(tc.action, tc.spec)
			}
		})
	}
}
