package protecteddata

import (
	"testing"
	"time"
)

func baseIntent() DisclosureIntent {
	return DisclosureIntent{
		ValueID:           "prv_1",
		MandateID:         "mnd_1",
		TaskID:            "tsk_1",
		ParentOperationID: "op_parent",
		ChildOperationID:  "op_child",
		Capability:        "insurance",
		Sink:              SinkAPIField,
		Destination:       "aetna.com",
		Field:             "member_id",
		Projection:        ProjectionFull,
	}
}

func TestAttemptKey_StableAndKeyedOnlyOnAttemptFields(t *testing.T) {
	base := baseIntent()
	want := base.AttemptKey()

	// The same attempt fields yield the same key, so a crash replay rematerializes.
	if got := baseIntent().AttemptKey(); got != want {
		t.Fatalf("AttemptKey not stable: %q vs %q", got, want)
	}

	// Mandate, task, and parent op do not define the attempt, so changing them
	// must not change the key.
	same := base
	same.MandateID = "other"
	same.TaskID = "other"
	same.ParentOperationID = "other"
	if got := same.AttemptKey(); got != want {
		t.Fatalf("AttemptKey changed on a non-attempt field: %q vs %q", got, want)
	}

	// Each attempt field must change the key.
	cases := []struct {
		name   string
		mutate func(*DisclosureIntent)
	}{
		{"child_op", func(i *DisclosureIntent) { i.ChildOperationID = "x" }},
		{"value", func(i *DisclosureIntent) { i.ValueID = "x" }},
		{"capability", func(i *DisclosureIntent) { i.Capability = "x" }},
		{"field", func(i *DisclosureIntent) { i.Field = "x" }},
		{"destination", func(i *DisclosureIntent) { i.Destination = "x" }},
		{"projection", func(i *DisclosureIntent) { i.Projection = ProjectionLast4 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			tc.mutate(&in)
			if got := in.AttemptKey(); got == want {
				t.Fatalf("AttemptKey unchanged after mutating %s", tc.name)
			}
		})
	}
}

// Length-prefix framing must stop a boundary shift from colliding: moving a
// character across a field boundary has to change the key.
func TestAttemptKey_FramingResistsBoundaryShift(t *testing.T) {
	a := baseIntent()
	a.Capability = "ab"
	a.Field = "c"

	b := baseIntent()
	b.Capability = "a"
	b.Field = "bc"

	if a.AttemptKey() == b.AttemptKey() {
		t.Fatal("AttemptKey collided across a field boundary shift")
	}
}

// An authorization to pay one amount at one merchant must not be reusable for a
// different purchase, so every allowance field is part of the attempt identity.
func TestAttemptKey_AllowanceBindsThePurchase(t *testing.T) {
	base := baseIntent()
	payingAt(SinkPayment)(&base)

	cases := []struct {
		name   string
		mutate func(*Allowance)
	}{
		{name: "amount", mutate: func(a *Allowance) { a.MaxAmount = 9999 }},
		{name: "currency", mutate: func(a *Allowance) { a.Currency = "eur" }},
		{name: "merchant", mutate: func(a *Allowance) { a.MerchantID = "other_corp" }},
		{name: "checkout session", mutate: func(a *Allowance) { a.CheckoutSessionID = "csn_other" }},
		{name: "expiry", mutate: func(a *Allowance) { a.ExpiresAt = a.ExpiresAt.Add(time.Hour) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			other := baseIntent()
			payingAt(SinkPayment)(&other)
			tc.mutate(other.Allowance)
			if other.AttemptKey() == base.AttemptKey() {
				t.Fatalf("AttemptKey ignored a change of %s", tc.name)
			}
		})
	}
}

// payingAt builds a well formed payment disclosure aimed at the given sink, so a
// case only has to say which sink it is testing.
func payingAt(sink Sink) func(*DisclosureIntent) {
	return func(i *DisclosureIntent) {
		a := validAllowance()
		i.Sink, i.Projection, i.Allowance = sink, ProjectionFull, &a
	}
}

func TestDisclosureIntent_Validate(t *testing.T) {
	cases := []struct {
		name    string
		kind    Kind
		mutate  func(*DisclosureIntent)
		wantErr bool
	}{
		{"ok", KindInsuranceMemberID, nil, false},
		{"empty value", KindInsuranceMemberID, func(i *DisclosureIntent) { i.ValueID = "" }, true},
		{"empty child op", KindInsuranceMemberID, func(i *DisclosureIntent) { i.ChildOperationID = "" }, true},
		{"bad sink", KindInsuranceMemberID, func(i *DisclosureIntent) { i.Sink = "carrier_pigeon" }, true},
		{"projection illegal for kind", KindPassword, func(i *DisclosureIntent) { i.Projection = ProjectionLast4 }, true},
		{"payment instrument at the payment sink", KindPaymentInstrument, payingAt(SinkPayment), false},
		{"payment instrument into a browser field", KindPaymentInstrument, payingAt(SinkBrowserField), true},
		{"payment instrument down a phone line", KindPaymentInstrument, payingAt(SinkPhoneCounterparty), true},
		{"payment instrument into an api field", KindPaymentInstrument, payingAt(SinkAPIField), true},
		{"payment sink with a non-payment kind", KindSSN, payingAt(SinkPayment), true},
		{"payment without an allowance", KindPaymentInstrument, func(i *DisclosureIntent) {
			i.Sink, i.Projection, i.Allowance = SinkPayment, ProjectionFull, nil
		}, true},
		{"payment with a malformed allowance", KindPaymentInstrument, func(i *DisclosureIntent) {
			payingAt(SinkPayment)(i)
			i.Allowance.MaxAmount = 0
		}, true},
		{"allowance on a sink that cannot spend", KindSSN, func(i *DisclosureIntent) {
			a := validAllowance()
			i.Allowance = &a
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseIntent()
			if tc.mutate != nil {
				tc.mutate(&in)
			}
			err := in.Validate(tc.kind)
			if tc.wantErr != (err != nil) {
				t.Fatalf("Validate(%s) err = %v, wantErr = %v", tc.kind, err, tc.wantErr)
			}
		})
	}
}
