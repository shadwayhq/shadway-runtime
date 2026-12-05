package protectedstore

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// These are integration tests against a real Postgres; they self-skip when
// SHADWAYD_TEST_DATABASE_URL is unset (see newTestStore).

// vaultCard stores a payment processor reference under a subject and grants an
// actor membership. The stored value is a reference, never a card number: that is
// the whole point of the kind.
func vaultCard(t *testing.T, b *Broker) (valueID, subjectID, actorID, orgID string) {
	t.Helper()
	ctx := context.Background()
	subjectID, orgID = seedSubject(t, b.store)
	actorID = ids.New("act")
	if err := b.store.AddMembership(ctx, subjectID, actorID, "owner"); err != nil {
		t.Fatalf("AddMembership: %v", err)
	}
	meta, err := b.store.PutValue(ctx, PutValueParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID,
		SlotKey: "payment.card", Kind: protecteddata.KindPaymentInstrument,
		Plaintext: []byte("pm_1Q0PsIJvEtkwdCNYMSaVuRz6"), Display: []byte("Visa •••• 4242"),
	})
	if err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	return meta.ID, subjectID, actorID, orgID
}

// paymentIntent builds a purchase of the given amount at the given merchant host.
func paymentIntent(valueID, childOp, host string, amount int64, expires time.Time) protecteddata.DisclosureIntent {
	return protecteddata.DisclosureIntent{
		ValueID:          valueID,
		ChildOperationID: childOp,
		Capability:       "commerce.checkout",
		Sink:             protecteddata.SinkPayment,
		Destination:      host,
		Field:            "payment_method",
		Projection:       protecteddata.ProjectionFull,
		Allowance: &protecteddata.Allowance{
			Reason:            protecteddata.AllowanceReasonOneTime,
			MaxAmount:         amount,
			Currency:          "usd",
			CheckoutSessionID: "csn_" + childOp,
			MerchantID:        "acme_corp",
			ExpiresAt:         expires,
		},
	}
}

func TestAuthorize_PaymentNeedsApprovalWithoutConsent(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID, _ := vaultCard(t, b)

	intent := paymentIntent(valueID, "op1", "acme.example", 4820, time.Now().Add(time.Hour))
	dec, err := b.Authorize(ctx, intent, actorID)
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if dec.Outcome != OutcomeNeedsApproval {
		t.Fatalf("outcome = %v, want NeedsApproval", dec.Outcome)
	}
}

// A remembered approval is a cap, not a blank cheque: the same merchant at a
// higher amount has to be asked again.
func TestAuthorize_RememberedPaymentCapsTheAmount(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID, _ := vaultCard(t, b)
	expires := time.Now().Add(time.Hour)

	approved := paymentIntent(valueID, "op1", "acme.example", 4820, expires)
	if _, err := b.ApproveDisclosure(ctx, approved, actorID, "apr_1", true); err != nil {
		t.Fatalf("ApproveDisclosure: %v", err)
	}

	cases := []struct {
		name   string
		amount int64
		want   Outcome
	}{
		{name: "under the remembered cap", amount: 2000, want: OutcomeAuthorized},
		{name: "at the remembered cap", amount: 4820, want: OutcomeAuthorized},
		{name: "over the remembered cap", amount: 4821, want: OutcomeNeedsApproval},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			intent := paymentIntent(valueID, ids.New("op"), "acme.example", tc.amount, expires)
			dec, err := b.Authorize(ctx, intent, actorID)
			if err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			if dec.Outcome != tc.want {
				t.Fatalf("outcome = %v, want %v", dec.Outcome, tc.want)
			}
		})
	}
}

// A consent rule for one merchant must not settle a purchase at another, even
// when the destination host matches the pattern.
func TestAuthorize_RememberedPaymentIsMerchantAndCurrencyBound(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID, _ := vaultCard(t, b)
	expires := time.Now().Add(time.Hour)

	approved := paymentIntent(valueID, "op1", "acme.example", 4820, expires)
	if _, err := b.ApproveDisclosure(ctx, approved, actorID, "apr_1", true); err != nil {
		t.Fatalf("ApproveDisclosure: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*protecteddata.Allowance)
	}{
		{name: "other merchant", mutate: func(a *protecteddata.Allowance) { a.MerchantID = "other_corp" }},
		{name: "other currency", mutate: func(a *protecteddata.Allowance) { a.Currency = "eur" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			intent := paymentIntent(valueID, ids.New("op"), "acme.example", 2000, expires)
			tc.mutate(intent.Allowance)
			dec, err := b.Authorize(ctx, intent, actorID)
			if err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			if dec.Outcome != OutcomeNeedsApproval {
				t.Fatalf("outcome = %v, want NeedsApproval", dec.Outcome)
			}
		})
	}
}

func TestAuthorize_ExpiredAllowanceIsDenied(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID, _ := vaultCard(t, b)

	intent := paymentIntent(valueID, "op1", "acme.example", 4820, time.Now().Add(-time.Minute))
	dec, err := b.Authorize(ctx, intent, actorID)
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if dec.Outcome != OutcomeDenied {
		t.Fatalf("outcome = %v, want Denied", dec.Outcome)
	}
}

// An approval can sit for hours, so the window is judged again at materialize
// time. A purchase whose allowance has lapsed must not decrypt anything.
func TestMaterialize_RefusesAnExpiredAllowance(t *testing.T) {
	store := newTestStore(t)
	b := NewBroker(store, NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID, _ := vaultCard(t, b)

	expires := time.Now().Add(time.Minute)
	intent := paymentIntent(valueID, "op1", "acme.example", 4820, expires)
	auth, err := b.ApproveDisclosure(ctx, intent, actorID, "apr_1", false)
	if err != nil {
		t.Fatalf("ApproveDisclosure: %v", err)
	}

	// Move the store's clock past the allowance rather than sleeping.
	store.now = func() time.Time { return expires.Add(time.Minute) }

	if _, err := b.Materialize(ctx, auth.ID); err == nil {
		t.Fatal("Materialize returned a plaintext for a lapsed allowance")
	}
	if eventCount(t, b, valueID, "materialized") != 0 {
		t.Fatal("a lapsed allowance still recorded a materialization")
	}
}

// A payment instrument may reach the payment sink and nothing else. This is what
// keeps a compromised page from making the agent read a card into a form field.
func TestAuthorize_PaymentInstrumentIsRefusedAtEveryOtherSink(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID, _ := vaultCard(t, b)

	cases := []struct {
		name        string
		sink        protecteddata.Sink
		destination string
	}{
		{name: "browser field", sink: protecteddata.SinkBrowserField, destination: "https://acme.example/checkout"},
		{name: "phone counterparty", sink: protecteddata.SinkPhoneCounterparty, destination: "+15552003434"},
		{name: "api field", sink: protecteddata.SinkAPIField, destination: "acme.example"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			intent := paymentIntent(valueID, ids.New("op"), tc.destination, 4820, time.Now().Add(time.Hour))
			intent.Sink, intent.Allowance = tc.sink, nil
			dec, err := b.Authorize(ctx, intent, actorID)
			if err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			if dec.Outcome != OutcomeDenied {
				t.Fatalf("outcome = %v, want Denied", dec.Outcome)
			}
		})
	}
}

// A consent rule that can spend needs a cap, and one that cannot must not carry
// one. The store refuses both mistakes rather than storing a rule the broker
// would have to guess at.
func TestAddConsentRule_PaymentRequiresASpendCap(t *testing.T) {
	store := newTestStore(t)
	b := NewBroker(store, NewGuard(nil))
	ctx := context.Background()
	_, subjectID, actorID, orgID := vaultCard(t, b)

	limit := &protecteddata.Allowance{MaxAmount: 10000, Currency: "usd", MerchantID: "acme_corp"}
	cases := []struct {
		name     string
		sink     protecteddata.Sink
		spendCap *protecteddata.Allowance
		wantErr  bool
	}{
		{name: "payment with a cap", sink: protecteddata.SinkPayment, spendCap: limit},
		{name: "payment without a cap", sink: protecteddata.SinkPayment, wantErr: true},
		{name: "api field with a cap", sink: protecteddata.SinkAPIField, spendCap: limit, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.AddConsentRule(ctx, AddConsentRuleParams{
				OrgID: orgID, Mode: "test", SubjectID: subjectID, SlotKey: "payment.card",
				Sink: tc.sink, DestinationPtn: "acme.example",
				Projection: protecteddata.ProjectionFull, SpendCap: tc.spendCap,
				CreatedBy: actorID,
			})
			if tc.wantErr != (err != nil) {
				t.Fatalf("AddConsentRule error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
