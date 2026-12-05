package protecteddata

import (
	"testing"
	"time"
)

func validAllowance() Allowance {
	return Allowance{
		Reason:            AllowanceReasonOneTime,
		MaxAmount:         4820,
		Currency:          "usd",
		CheckoutSessionID: "csn_01HV3P3XYZ789",
		MerchantID:        "acme_corp",
		ExpiresAt:         time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC),
	}
}

func TestAllowanceValidate(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Allowance)
		wantErr bool
	}{
		{name: "ok"},
		{name: "recurring reason is not in the spec", mutate: func(a *Allowance) { a.Reason = "recurring" }, wantErr: true},
		{name: "empty reason", mutate: func(a *Allowance) { a.Reason = "" }, wantErr: true},
		{name: "zero amount", mutate: func(a *Allowance) { a.MaxAmount = 0 }, wantErr: true},
		{name: "negative amount", mutate: func(a *Allowance) { a.MaxAmount = -1 }, wantErr: true},
		{name: "uppercase currency", mutate: func(a *Allowance) { a.Currency = "USD" }, wantErr: true},
		{name: "long currency", mutate: func(a *Allowance) { a.Currency = "usdc" }, wantErr: true},
		{name: "empty checkout session", mutate: func(a *Allowance) { a.CheckoutSessionID = "" }, wantErr: true},
		{name: "empty merchant", mutate: func(a *Allowance) { a.MerchantID = "" }, wantErr: true},
		{name: "overlong merchant", mutate: func(a *Allowance) { a.MerchantID = string(make([]byte, 257)) }, wantErr: true},
		{name: "no expiry", mutate: func(a *Allowance) { a.ExpiresAt = time.Time{} }, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validAllowance()
			if tc.mutate != nil {
				tc.mutate(&a)
			}
			err := a.Validate()
			if tc.wantErr != (err != nil) {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestAllowanceExpired(t *testing.T) {
	a := validAllowance()
	if a.Expired(a.ExpiresAt.Add(-time.Second)) {
		t.Error("allowance expired before its expiry")
	}
	// Expiry is inclusive of the boundary: at the stated instant the allowance is
	// spent, so a clock landing exactly on it must not settle a purchase.
	if !a.Expired(a.ExpiresAt) {
		t.Error("allowance still live at its expiry instant")
	}
	if !a.Expired(a.ExpiresAt.Add(time.Second)) {
		t.Error("allowance still live after its expiry")
	}
}

func TestAllowanceWithin(t *testing.T) {
	granted := validAllowance()
	granted.MaxAmount = 10000

	cases := []struct {
		name   string
		mutate func(*Allowance)
		want   bool
	}{
		{name: "under the cap", mutate: func(a *Allowance) { a.MaxAmount = 4820 }, want: true},
		{name: "exactly the cap", mutate: func(a *Allowance) { a.MaxAmount = 10000 }, want: true},
		{name: "over the cap", mutate: func(a *Allowance) { a.MaxAmount = 10001 }},
		{name: "other merchant", mutate: func(a *Allowance) { a.MerchantID = "other_corp" }},
		{name: "other currency", mutate: func(a *Allowance) { a.Currency = "eur" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validAllowance()
			tc.mutate(&a)
			if got := a.Within(granted); got != tc.want {
				t.Fatalf("Within() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLooksLikeCardNumber(t *testing.T) {
	cases := []struct {
		name string
		give string
		want bool
	}{
		{name: "visa test pan", give: "4242424242424242", want: true},
		{name: "spaced pan", give: "4242 4242 4242 4242", want: true},
		{name: "dashed pan", give: "4242-4242-4242-4242", want: true},
		{name: "amex 15 digit", give: "378282246310005", want: true},
		{name: "fails luhn", give: "4242424242424243"},
		{name: "too short", give: "42424242424"},
		{name: "too long", give: "42424242424242424242"},
		{name: "psp payment method id", give: "pm_1Q0PsIJvEtkwdCNYMSaVuRz6"},
		{name: "stripe customer id", give: "cus_NffrFeUfNV2Hib"},
		{name: "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LooksLikeCardNumber([]byte(tc.give)); got != tc.want {
				t.Fatalf("LooksLikeCardNumber(%q) = %v, want %v", tc.give, got, tc.want)
			}
		})
	}
}
