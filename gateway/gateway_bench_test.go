package gateway_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/gateway"
)

// benchMandate is a realistically sized mandate: a capability scope, a dozen
// allow rules (one constrained and spend-bearing), deny rules, prohibitions and
// limits, so the benchmark walks the same branches a production decision does.
func benchMandate() shadway.Mandate {
	lo, hi := 100.0, 50000.0
	m := shadway.Mandate{
		ID: "mnd_bench", Version: 1, TaskID: "mnd_bench", Principal: "org_bench", Subject: "vendor",
		Capabilities: []string{"email", "pay", "browser"},
		Prohibitions: []string{"account.delete", "password.change", "pay.wire_international"},
		Limits:       shadway.Limits{MaxSpendMinor: 500000, MaxActions: 200, MaxReadActions: 1000},
		ExpiresAt:    time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		OnBoundary:   shadway.BoundaryPause,
		Deny:         []shadway.Rule{{ID: "deny-bcc", Action: "email.send", Params: map[string]any{"bcc": "*"}}},
	}
	for i := 0; i < 10; i++ {
		m.Allow = append(m.Allow, shadway.Rule{ID: fmt.Sprintf("allow-browser-%d", i), Action: fmt.Sprintf("browser.step_%d", i)})
	}
	m.Allow = append(m.Allow,
		shadway.Rule{ID: "allow-email", Action: "email.send"},
		shadway.Rule{
			ID: "allow-pay", Action: "pay.transfer", SpendBearing: true,
			Constraints: []shadway.Constraint{{Key: "amount_minor", Min: &lo, Max: &hi}},
		},
	)
	return m
}

// BenchmarkEvaluate measures one gateway decision, the deterministic check on
// every proposed action. It must stay far inside the classifier fast path's
// 5 ms budget.
func BenchmarkEvaluate(b *testing.B) {
	m := benchMandate()
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		action shadway.Action
	}{
		{name: "allowed email", action: shadway.Action{Name: "email.send", Effect: shadway.EffectWrite, Audience: []string{"a@example.com"}, Params: map[string]any{"to": "a@example.com"}}},
		{name: "constrained spend", action: shadway.Action{Name: "pay.transfer", Effect: shadway.EffectWrite, Params: map[string]any{"amount_minor": float64(2500)}}},
		{name: "prohibited", action: shadway.Action{Name: "account.delete", Effect: shadway.EffectIrreversible}},
		{name: "out of scope", action: shadway.Action{Name: "phone.call", Effect: shadway.EffectWrite}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			st := gateway.State{SpentMinor: 1000, ActionCount: 3}
			b.ReportAllocs()
			for b.Loop() {
				_ = gateway.Evaluate(m, tc.action, st, now)
			}
		})
	}
}
