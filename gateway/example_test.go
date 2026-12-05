package gateway_test

import (
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/gateway"
)

// A procurement mandate: the agent may email suppliers and pay them, within a
// spend cap. The model proposes each action; the gateway alone rules on it.
func Example() {
	now := time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC)
	mandate := shadway.Mandate{
		ID:           "mnd_example",
		Version:      1,
		Principal:    "ops@acme.example",
		Subject:      "supplier:northwind",
		Capabilities: []string{"email", "payments"},
		Allow: []shadway.Rule{
			{ID: "email-supplier", Action: "email.send"},
			{ID: "pay-supplier", Action: "payments.pay", SpendBearing: true},
		},
		Limits:     shadway.Limits{MaxSpendMinor: 50000}, // $500.00
		ExpiresAt:  now.Add(30 * 24 * time.Hour),
		OnBoundary: shadway.BoundaryPause,
	}

	proposals := []shadway.Action{
		{Name: "email.send", Params: map[string]any{"to": "sales@northwind.example"}},
		// A capability the principal never granted, however the model phrases it.
		{Name: "phone.call", Params: map[string]any{"to": "+13125550147"}},
		// A payment that leaves out its amount does not get to skip the cap.
		{Name: "payments.pay"},
		{Name: "payments.pay", Params: map[string]any{"amount_minor": float64(42000)}},
		// Over the cap: a person decides, not the model.
		{Name: "payments.pay", Params: map[string]any{"amount_minor": float64(72000)}},
	}
	for _, a := range proposals {
		d := gateway.Evaluate(mandate, a, gateway.State{}, now)
		fmt.Printf("%-13s %-5s %s\n", a.Name, d.Verdict, d.Reason)
	}
	// Output:
	// email.send    allow allowed
	// phone.call    deny  no_capability
	// payments.pay  deny  undeclared_spend
	// payments.pay  allow allowed
	// payments.pay  pause limit_exceeded:spend
}
