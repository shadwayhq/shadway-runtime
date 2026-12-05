package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

type publishedPlan struct {
	plan      billingplan.Name
	effective time.Time
	owner     string
}

// memoryBillingStore is an in-memory BillingStore. Command claiming mirrors
// the storage contract: same key and request replays, different request
// conflicts.
type memoryBillingStore struct {
	account   *storage.BillingAccount
	commands  map[string]storage.BillingCommand
	plans     []publishedPlan
	syncs     int
	customers map[string]string
	scheduled bool
	bindErr   error
	// sandboxOwner maps a person to the first organization they put on Sandbox.
	sandboxOwner map[string]string
	holds        map[string]bool
}

func newMemoryStore() *memoryBillingStore {
	return &memoryBillingStore{commands: map[string]storage.BillingCommand{}, customers: map[string]string{}, sandboxOwner: map[string]string{}, holds: map[string]bool{}}
}

func (m *memoryBillingStore) GetOrganization(_ context.Context, id string) (storage.Organization, error) {
	return storage.Organization{ID: id, Name: "Acme"}, nil
}

func (m *memoryBillingStore) EnsureBillingAccount(_ context.Context, org string) (storage.BillingAccount, error) {
	if m.account == nil {
		m.account = &storage.BillingAccount{OrgID: org}
	}
	return *m.account, nil
}

func (m *memoryBillingStore) GetBillingAccount(context.Context, string) (storage.BillingAccount, error) {
	if m.account == nil {
		return storage.BillingAccount{}, storage.ErrNotFound
	}
	return *m.account, nil
}

func (m *memoryBillingStore) SetBillingStripeCustomer(_ context.Context, _, id string) error {
	m.account.StripeCustomerID = id
	return nil
}

func (m *memoryBillingStore) SetBillingMetronomeCustomer(_ context.Context, _, id string) error {
	m.account.MetronomeCustomerID = id
	return nil
}

func (m *memoryBillingStore) BindBillingContract(_ context.Context, _, id string, at time.Time) error {
	if m.bindErr != nil {
		return m.bindErr
	}
	m.account.ContractID, m.account.UsageStartedAt = id, at
	return nil
}

func (m *memoryBillingStore) RequestBillingSync(context.Context, string) error {
	m.syncs++
	return nil
}

func (m *memoryBillingStore) RequestBillingSyncForCustomer(_ context.Context, provider, id string) (string, bool, error) {
	m.customers[provider] = id
	return "org_1", true, nil
}

func (m *memoryBillingStore) ClaimBillingCommand(_ context.Context, org, kind, key string, request json.RawMessage, _ time.Duration) (storage.BillingCommand, bool, error) {
	id := kind + ":" + key
	if existing, ok := m.commands[id]; ok {
		if string(existing.Request) != string(request) {
			return storage.BillingCommand{}, false, storage.ErrBillingCommandConflict
		}
		return existing, false, nil
	}
	command := storage.BillingCommand{ID: id, OrgID: org, Kind: kind, State: storage.BillingCommandPending, Request: request, CreatedAt: time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC)}
	m.commands[id] = command
	return command, true, nil
}

func (m *memoryBillingStore) GetBillingCommand(_ context.Context, _, _, id string) (storage.BillingCommand, error) {
	command, ok := m.commands[id]
	if !ok {
		return storage.BillingCommand{}, storage.ErrNotFound
	}
	return command, nil
}

func (m *memoryBillingStore) UpdateBillingCommand(_ context.Context, id, state string, result json.RawMessage) error {
	command := m.commands[id]
	if command.State == storage.BillingCommandSucceeded {
		return nil
	}
	command.State, command.Result = state, result
	m.commands[id] = command
	return nil
}

func (m *memoryBillingStore) GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error) {
	for i := len(m.plans) - 1; i >= 0; i-- {
		if !m.plans[i].effective.After(time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC)) {
			limits, _ := billingplan.Standard(m.plans[i].plan)
			return storage.PlanEntitlement{Plan: m.plans[i].plan, EffectiveAt: m.plans[i].effective, Limits: limits}, nil
		}
	}
	return storage.PlanEntitlement{}, storage.ErrNotFound
}

func (m *memoryBillingStore) GetScheduledPlan(context.Context, string) (storage.PlanEntitlement, error) {
	if m.scheduled {
		return storage.PlanEntitlement{Plan: billingplan.Sandbox, EffectiveAt: billingNow.Add(24 * time.Hour)}, nil
	}
	return storage.PlanEntitlement{}, storage.ErrNotFound
}

func (m *memoryBillingStore) PublishPlan(_ context.Context, _, _ string, plan billingplan.Name, effective time.Time, owner string) error {
	m.plans = append(m.plans, publishedPlan{plan: plan, effective: effective, owner: owner})
	return nil
}

func (m *memoryBillingStore) SandboxCreditEligible(_ context.Context, org, owner string) (bool, error) {
	first, ok := m.sandboxOwner[owner]
	if !ok {
		m.sandboxOwner[owner] = org
		return true, nil
	}
	return first == org, nil
}

func (m *memoryBillingStore) SetBillingPaymentHold(_ context.Context, customer string, hold bool) (string, bool, error) {
	m.holds[customer] = hold
	return "org_1", true, nil
}

type fakeLedger struct {
	contracts []billing.ContractRequest
	changes   []billing.PlanChange
	topUps    []billing.TopUp
	account   billing.LedgerAccount
	changeErr error
}

func (f *fakeLedger) EnsureCustomer(context.Context, billing.Customer) (string, error) {
	return "met_1", nil
}

func (f *fakeLedger) EnsureContract(_ context.Context, request billing.ContractRequest) (string, error) {
	f.contracts = append(f.contracts, request)
	return "contract_1", nil
}

func (f *fakeLedger) ChangePlan(_ context.Context, change billing.PlanChange) error {
	f.changes = append(f.changes, change)
	return f.changeErr
}

func (f *fakeLedger) BuyCredit(_ context.Context, topUp billing.TopUp) error {
	f.topUps = append(f.topUps, topUp)
	return nil
}

func (f *fakeLedger) Account(context.Context, string, string) (billing.LedgerAccount, error) {
	return f.account, nil
}

func (f *fakeLedger) Ingest(context.Context, []billing.UsageEvent) error { return nil }

func (f *fakeLedger) DashboardURL(context.Context, string, billing.DashboardView) (string, error) {
	return "https://embed.metronome.test", nil
}

func (f *fakeLedger) ParseWebhook(http.Header, []byte) (billing.Event, error) {
	return billing.Event{CustomerID: "met_1"}, nil
}

type fakePayments struct {
	card  bool
	event billing.Event
}

func (f *fakePayments) TopUpStatus(context.Context, string, string) (string, error) {
	return billing.PaymentPending, nil
}

func (f *fakePayments) ChargeCustomer(context.Context, string) (string, error) {
	return "cus_disputed", nil
}

func (f *fakePayments) EnsureCustomer(context.Context, billing.Customer) (string, error) {
	return "cus_1", nil
}

func (f *fakePayments) Account(context.Context, string) (billing.PaymentAccount, error) {
	return billing.PaymentAccount{PaymentMethod: f.card}, nil
}

func (f *fakePayments) SetupURL(context.Context, string) (string, error) {
	return "https://checkout.stripe.test", nil
}

func (f *fakePayments) PortalURL(context.Context, string) (string, error) {
	return "https://billing.stripe.test", nil
}

func (f *fakePayments) ParseWebhook(http.Header, []byte) (billing.Event, error) {
	return f.event, nil
}

var (
	billingNow = time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC)
	admin      = BillingActor{OrgID: "org_1", UserID: "user_1", Mode: "live", CanManage: true}
)

func newBillingFixture(t *testing.T, card bool) (*Billing, *memoryBillingStore, *fakeLedger, *fakePayments) {
	t.Helper()
	store, ledger, payments := newMemoryStore(), &fakeLedger{}, &fakePayments{card: card}
	svc, err := NewBilling(store, ledger, payments, fixedClock{now: billingNow})
	if err != nil {
		t.Fatal(err)
	}
	return svc, store, ledger, payments
}

func TestChangePlanEnrollsIntoSandbox(t *testing.T) {
	svc, store, ledger, _ := newBillingFixture(t, false)

	change, err := svc.ChangePlan(context.Background(), admin, "enroll-sandbox", billing.PlanSandbox)
	if err != nil {
		t.Fatal(err)
	}
	if change.Status != "completed" || change.Plan != billing.PlanSandbox {
		t.Fatalf("change=%+v", change)
	}
	if store.account.StripeCustomerID != "cus_1" || store.account.MetronomeCustomerID != "met_1" || store.account.ContractID != "contract_1" {
		t.Fatalf("account=%+v", store.account)
	}
	if len(ledger.contracts) != 1 || !ledger.contracts[0].StartingAt.Equal(billingNow.Truncate(time.Hour)) {
		t.Fatalf("contracts=%+v", ledger.contracts)
	}
	if !store.account.UsageStartedAt.Equal(billingNow) {
		t.Fatal("usage before enrollment would be billed")
	}
	if len(store.plans) != 1 || store.plans[0].plan != billingplan.Sandbox || store.plans[0].owner != "user_1" {
		t.Fatalf("plans=%+v", store.plans)
	}
}

func TestPaidPlanRequiresASavedCard(t *testing.T) {
	svc, store, ledger, _ := newBillingFixture(t, false)

	if _, err := svc.ChangePlan(context.Background(), admin, "developer-no-card", billing.PlanDeveloper); !errors.Is(err, ErrPaymentMethodRequired) {
		t.Fatalf("err=%v", err)
	}
	if len(ledger.contracts) != 0 || len(store.plans) != 0 {
		t.Fatal("a paid plan started without a card")
	}
	// Replaying the key reports the same refusal rather than retrying.
	if _, err := svc.ChangePlan(context.Background(), admin, "developer-no-card", billing.PlanDeveloper); !errors.Is(err, ErrPaymentMethodRequired) {
		t.Fatalf("replay err=%v", err)
	}
}

func TestUpgradeAppliesAtOnce(t *testing.T) {
	svc, store, ledger, _ := newBillingFixture(t, true)
	if _, err := svc.ChangePlan(context.Background(), admin, "enroll-developer", billing.PlanDeveloper); err != nil {
		t.Fatal(err)
	}

	change, err := svc.ChangePlan(context.Background(), admin, "upgrade-scale", billing.PlanScale)
	if err != nil {
		t.Fatal(err)
	}
	if change.Status != "completed" {
		t.Fatalf("change=%+v", change)
	}
	// The new plan starts at the current hour; the old one ends at the next.
	if len(ledger.changes) != 1 || !ledger.changes[0].At.Equal(time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)) ||
		!ledger.changes[0].EndAt.Equal(time.Date(2026, 9, 15, 11, 0, 0, 0, time.UTC)) || ledger.changes[0].Plan != billing.PlanScale {
		t.Fatalf("ledger change=%+v", ledger.changes)
	}
	last := store.plans[len(store.plans)-1]
	if last.plan != billingplan.Scale || last.effective.After(billingNow) {
		t.Fatalf("upgraded limits are not immediate: %+v", last)
	}
}

func TestDowngradeWaitsForThePaidPeriodToEnd(t *testing.T) {
	svc, store, ledger, _ := newBillingFixture(t, true)
	if _, err := svc.ChangePlan(context.Background(), admin, "enroll-scale", billing.PlanScale); err != nil {
		t.Fatal(err)
	}
	periodEnd := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	ledger.account = billing.LedgerAccount{PeriodEndsAt: &periodEnd}

	change, err := svc.ChangePlan(context.Background(), admin, "downgrade-sandbox", billing.PlanSandbox)
	if err != nil {
		t.Fatal(err)
	}
	if change.Status != "scheduled" || change.EffectiveAt == nil || !change.EffectiveAt.Equal(periodEnd) {
		t.Fatalf("change=%+v", change)
	}
	if !ledger.changes[0].At.Equal(periodEnd) {
		t.Fatalf("ledger change at %v", ledger.changes[0].At)
	}
	if last := store.plans[len(store.plans)-1]; last.plan != billingplan.Sandbox || !last.effective.Equal(periodEnd) {
		t.Fatalf("downgrade limits=%+v", last)
	}
}

func TestPlanChangeRefusedWhileAnotherIsScheduled(t *testing.T) {
	svc, _, ledger, _ := newBillingFixture(t, true)
	if _, err := svc.ChangePlan(context.Background(), admin, "enroll-scale-2", billing.PlanScale); err != nil {
		t.Fatal(err)
	}
	ledger.changeErr = billing.ErrPlanChangeScheduled
	if _, err := svc.ChangePlan(context.Background(), admin, "developer-while-scheduled", billing.PlanDeveloper); !errors.Is(err, ErrPlanChangeScheduled) {
		t.Fatalf("err=%v", err)
	}
}

func TestPlanChangeKeyReuseWithDifferentPlanConflicts(t *testing.T) {
	svc, _, _, _ := newBillingFixture(t, true)
	if _, err := svc.ChangePlan(context.Background(), admin, "same-key-1", billing.PlanSandbox); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ChangePlan(context.Background(), admin, "same-key-1", billing.PlanScale); !errors.Is(err, ErrBillingRequestConflict) {
		t.Fatalf("err=%v", err)
	}
}

func TestTopUpRequiresAPaidPlanAndIsIdempotent(t *testing.T) {
	svc, store, ledger, _ := newBillingFixture(t, true)
	if _, err := svc.TopUp(context.Background(), admin, "topup-key-1", 5000); !errors.Is(err, ErrBillingNotEnrolled) {
		t.Fatalf("unenrolled err=%v", err)
	}
	if _, err := svc.ChangePlan(context.Background(), admin, "enroll-sandbox-2", billing.PlanSandbox); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TopUp(context.Background(), admin, "topup-key-1", 5000); !errors.Is(err, ErrPurchasesNotIncluded) {
		t.Fatalf("sandbox err=%v", err)
	}
	store.plans = append(store.plans, publishedPlan{plan: billingplan.Developer, effective: billingNow})
	if _, err := svc.TopUp(context.Background(), admin, "topup-key-2", 2000); !errors.Is(err, ErrBillingInput) {
		t.Fatalf("below minimum err=%v", err)
	}

	first, err := svc.TopUp(context.Background(), admin, "topup-key-3", 5000)
	if err != nil || first.Status != "pending" || first.AmountCents != 5000 {
		t.Fatalf("top-up=%+v err=%v", first, err)
	}
	again, err := svc.TopUp(context.Background(), admin, "topup-key-3", 5000)
	if err != nil || again.ID != first.ID {
		t.Fatalf("replay=%+v err=%v", again, err)
	}
	if len(ledger.topUps) != 2 || ledger.topUps[0].ID != ledger.topUps[1].ID {
		t.Fatal("a replayed top-up used a different provider identity")
	}
}

func TestStripeWebhookSettlesTopUpAndRequestsSync(t *testing.T) {
	svc, store, _, payments := newBillingFixture(t, true)
	if _, err := svc.ChangePlan(context.Background(), admin, "enroll-developer-2", billing.PlanDeveloper); err != nil {
		t.Fatal(err)
	}
	topUp, err := svc.TopUp(context.Background(), admin, "topup-key-4", 5000)
	if err != nil {
		t.Fatal(err)
	}
	payments.event = billing.Event{CustomerID: "cus_1", TopUpID: topUp.ID, Payment: billing.PaymentPaid}

	if err := svc.HandleWebhook(context.Background(), "stripe", http.Header{}, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	settled, err := svc.GetTopUp(context.Background(), admin, topUp.ID)
	if err != nil || settled.Status != "paid" {
		t.Fatalf("top-up=%+v err=%v", settled, err)
	}
	if store.customers["stripe"] != "cus_1" {
		t.Fatal("webhook did not schedule an account refresh")
	}
}

func TestPurchaseReady(t *testing.T) {
	cases := []struct {
		name      string
		account   *storage.BillingAccount
		liveCard  bool
		wantErr   error
		wantSyncs int
	}{
		{name: "no account", wantErr: ErrPaymentMethodRequired},
		{name: "no stripe customer", account: &storage.BillingAccount{}, wantErr: ErrPaymentMethodRequired},
		{name: "cached card", account: &storage.BillingAccount{StripeCustomerID: "cus_1", PaymentMethod: true}},
		{name: "card saved since the last sync", account: &storage.BillingAccount{StripeCustomerID: "cus_1"}, liveCard: true, wantSyncs: 1},
		{name: "no card at stripe either", account: &storage.BillingAccount{StripeCustomerID: "cus_1"}, wantErr: ErrPaymentMethodRequired},
		{name: "unpaid invoice", account: &storage.BillingAccount{StripeCustomerID: "cus_1", PaymentMethod: true, Delinquent: true}, wantErr: ErrPaymentPastDue},
		{name: "open chargeback", account: &storage.BillingAccount{StripeCustomerID: "cus_1", PaymentMethod: true, PaymentHold: true}, wantErr: ErrPaymentPastDue},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, _, _ := newBillingFixture(t, tc.liveCard)
			store.account = tc.account
			if err := svc.PurchaseReady(context.Background(), "org_1"); !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if store.syncs != tc.wantSyncs {
				t.Fatalf("syncs = %d, want %d", store.syncs, tc.wantSyncs)
			}
		})
	}
}

func TestPaymentSessionChoosesSetupOrPortal(t *testing.T) {
	svc, _, _, payments := newBillingFixture(t, false)
	session, err := svc.PaymentSession(context.Background(), admin)
	if err != nil || session.Kind != "setup" {
		t.Fatalf("session=%+v err=%v", session, err)
	}
	payments.card = true
	session, err = svc.PaymentSession(context.Background(), admin)
	if err != nil || session.Kind != "manage" {
		t.Fatalf("session=%+v err=%v", session, err)
	}
}

func TestBillingRequiresAHumanAdministratorInLiveMode(t *testing.T) {
	svc, _, _, _ := newBillingFixture(t, true)
	machine := BillingActor{OrgID: "org_1", Mode: "live"}
	if _, err := svc.ChangePlan(context.Background(), machine, "enroll-key-9", billing.PlanSandbox); !errors.Is(err, ErrBillingPermission) {
		t.Fatalf("machine err=%v", err)
	}
	test := admin
	test.Mode = "test"
	if _, err := svc.Account(context.Background(), test); !errors.Is(err, ErrLiveModeRequired) {
		t.Fatalf("test-mode err=%v", err)
	}
}

func TestUnconfiguredBillingIsUnavailable(t *testing.T) {
	svc, err := NewBilling(newMemoryStore(), nil, nil, fixedClock{now: billingNow})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ChangePlan(context.Background(), admin, "enroll-key-10", billing.PlanSandbox); !errors.Is(err, ErrBillingUnavailable) {
		t.Fatalf("err=%v", err)
	}
	if view, err := svc.Account(context.Background(), admin); err != nil || view.Status != BillingNotEnrolled {
		t.Fatalf("account=%+v err=%v", view, err)
	}
}

func TestFormatCents(t *testing.T) {
	cases := []struct {
		cents string
		want  string
	}{
		{cents: "2500", want: "25.00"},
		{cents: "1840.5", want: "18.41"},
		{cents: "-12.5", want: "-0.13"},
		{cents: "0", want: "0.00"},
	}
	for _, tc := range cases {
		if got, ok := FormatCents(tc.cents); !ok || got != tc.want {
			t.Errorf("FormatCents(%q)=%q, want %q", tc.cents, got, tc.want)
		}
	}
}

func TestEnrollmentResumesAfterACrashWithoutEditingTheContract(t *testing.T) {
	svc, store, ledger, _ := newBillingFixture(t, true)
	store.bindErr = errors.New("database unavailable")
	if _, err := svc.ChangePlan(context.Background(), admin, "enroll-crash-1", billing.PlanDeveloper); err == nil {
		t.Fatal("bind failure was swallowed")
	}
	store.bindErr = nil
	change, err := svc.ChangePlan(context.Background(), admin, "enroll-crash-1", billing.PlanDeveloper)
	if err != nil || change.Status != "completed" {
		t.Fatalf("resumed change=%+v err=%v", change, err)
	}
	if len(ledger.changes) != 0 {
		t.Fatal("a resumed enrollment edited the contract it had just created")
	}
	if store.account.ContractID == "" {
		t.Fatal("resumed enrollment did not bind the contract")
	}
}

func TestPlanChangeRefusedWhileADowngradeIsScheduledLocally(t *testing.T) {
	svc, store, ledger, _ := newBillingFixture(t, true)
	if _, err := svc.ChangePlan(context.Background(), admin, "enroll-scale-3", billing.PlanScale); err != nil {
		t.Fatal(err)
	}
	store.scheduled = true
	if _, err := svc.ChangePlan(context.Background(), admin, "back-to-scale", billing.PlanScale); !errors.Is(err, ErrPlanChangeScheduled) {
		t.Fatalf("err=%v", err)
	}
	if len(ledger.changes) != 0 {
		t.Fatal("the contract was edited while a change was scheduled")
	}
}

func TestInterruptedPlanChangeExpires(t *testing.T) {
	store, ledger, payments := newMemoryStore(), &fakeLedger{}, &fakePayments{card: true}
	early, err := NewBilling(store, ledger, payments, fixedClock{now: billingNow})
	if err != nil {
		t.Fatal(err)
	}
	store.bindErr = errors.New("crash")
	if _, err := early.ChangePlan(context.Background(), admin, "stale-change-1", billing.PlanSandbox); err == nil {
		t.Fatal("expected the first attempt to fail")
	}
	store.bindErr = nil
	late, err := NewBilling(store, ledger, payments, fixedClock{now: billingNow.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := late.ChangePlan(context.Background(), admin, "stale-change-1", billing.PlanSandbox); !errors.Is(err, ErrPlanChangeExpired) {
		t.Fatalf("err=%v", err)
	}
}

func TestSandboxCreditGoesToAPersonsFirstOrganizationOnly(t *testing.T) {
	svc, _, ledger, _ := newBillingFixture(t, false)
	if _, err := svc.ChangePlan(context.Background(), admin, "first-sandbox", billing.PlanSandbox); err != nil {
		t.Fatal(err)
	}
	second, store2, ledger2, _ := newBillingFixture(t, false)
	store2.sandboxOwner = map[string]string{"user_1": "org_1"}
	other := admin
	other.OrgID = "org_2"
	if _, err := second.ChangePlan(context.Background(), other, "second-sandbox", billing.PlanSandbox); err != nil {
		t.Fatal(err)
	}
	if ledger.contracts[0].NoCredit || !ledger2.contracts[0].NoCredit {
		t.Fatalf("first=%+v second=%+v", ledger.contracts[0], ledger2.contracts[0])
	}
}

func TestDisputeWebhookHoldsTheChargedCustomer(t *testing.T) {
	svc, store, _, payments := newBillingFixture(t, true)
	payments.event = billing.Event{Hold: billing.HoldSet, ChargeID: "ch_1"}
	if err := svc.HandleWebhook(context.Background(), "stripe", http.Header{}, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if !store.holds["cus_disputed"] {
		t.Fatal("an open chargeback did not hold the account")
	}
	payments.event = billing.Event{Hold: billing.HoldClear, ChargeID: "ch_1"}
	if err := svc.HandleWebhook(context.Background(), "stripe", http.Header{}, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if store.holds["cus_disputed"] {
		t.Fatal("a won dispute did not release the hold")
	}
}
