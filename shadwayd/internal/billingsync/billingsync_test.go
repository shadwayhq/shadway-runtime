package billingsync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func measurement(meter, unit string) storage.BillingExport {
	started := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	return storage.BillingExport{
		UsageID: "usage-1", OrgID: "org-1", MandateID: "mandate-1",
		Meter: meter, Unit: unit, Units: 42, At: started.Add(time.Hour),
		CredentialOwner: "shadway", CustomerID: "customer-1", ContractID: "contract-1", UsageStartedAt: &started,
		Dimensions: map[string]json.RawMessage{
			"adapter": json.RawMessage(`"anthropic"`), "model": json.RawMessage(`"claude-sonnet-4-5"`),
			"purpose": json.RawMessage(`"plan"`),
		},
	}
}

func TestToEvent(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(*storage.BillingExport)
		wantReason string
	}{
		{name: "managed model tokens"},
		{name: "phone minutes", mutate: func(m *storage.BillingExport) { m.Meter, m.Unit = "phone_connected_milliseconds", "millisecond" }},
		{name: "SMS segments", mutate: func(m *storage.BillingExport) { m.Meter, m.Unit = "sms_outbound_segments", "segment" }},
		{name: "accepted email", mutate: func(m *storage.BillingExport) { m.Meter, m.Unit = "email_sent_count", "count" }},
		{name: "deep search", mutate: func(m *storage.BillingExport) { m.Meter, m.Unit = "deep_search_count", "count" }},
		{name: "unenrolled organization", mutate: func(m *storage.BillingExport) { m.CustomerID, m.ContractID = "", "" }, wantReason: "not_enrolled"},
		{name: "before enrollment", mutate: func(m *storage.BillingExport) { m.At = m.UsageStartedAt.Add(-time.Second) }, wantReason: "before_enrollment"},
		{name: "operational meter", mutate: func(m *storage.BillingExport) { m.Meter, m.Unit = "action_count", "count" }, wantReason: "operational_meter"},
		{name: "raw input total is not priced", mutate: func(m *storage.BillingExport) { m.Meter = "model_reported_input_tokens" }, wantReason: "operational_meter"},
		{name: "customer API key", mutate: func(m *storage.BillingExport) { m.CredentialOwner = "customer" }, wantReason: "customer_credential"},
		{name: "wrong unit", mutate: func(m *storage.BillingExport) { m.Unit = "count" }, wantReason: "unexpected_unit"},
		{name: "model without identity", mutate: func(m *storage.BillingExport) { delete(m.Dimensions, "model") }, wantReason: "missing_model_dimensions"},
		{name: "correction", mutate: func(m *storage.BillingExport) { m.CorrectionOf = "usage-0" }, wantReason: "correction_requires_review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := measurement("model_output_tokens", "token")
			if tc.mutate != nil {
				tc.mutate(&item)
			}
			event, reason := toEvent(item)
			if reason != tc.wantReason {
				t.Fatalf("reason=%q, want %q", reason, tc.wantReason)
			}
			if reason != "" {
				return
			}
			if event.CustomerID != "customer-1" || event.EventType != EventType || event.Properties["meter"] != item.Meter || event.Properties["quantity"] != int64(42) {
				t.Fatalf("event=%+v", event)
			}
			if _, leaked := event.Properties["purpose"]; leaked {
				t.Fatal("a dimension outside the allowlist reached Metronome")
			}
		})
	}
}

func TestTransactionIDIsStable(t *testing.T) {
	if transactionID("usage-1") != transactionID("usage-1") || transactionID("usage-1") == transactionID("usage-2") {
		t.Fatal("transaction IDs must be stable per usage row and distinct across rows")
	}
}

type fakeExportStore struct {
	batch    storage.BillingExportBatch
	settled  map[string][]string
	retried  []string
	exported []string
}

func (f *fakeExportStore) LeaseBillingExports(context.Context, int32) (storage.BillingExportBatch, error) {
	return f.batch, nil
}

func (f *fakeExportStore) SettleBillingExports(_ context.Context, _, state, reason string, ids []string) error {
	f.settled[state+":"+reason] = append(f.settled[state+":"+reason], ids...)
	return nil
}

func (f *fakeExportStore) RetryBillingExports(_ context.Context, _, _ string, ids []string) error {
	f.retried = append(f.retried, ids...)
	return nil
}

func (f *fakeExportStore) MarkBillingUsageExported(_ context.Context, orgs []string) error {
	f.exported = append(f.exported, orgs...)
	return nil
}

type fakeLedger struct {
	billing.Ledger
	mu         sync.Mutex
	ingested   []billing.UsageEvent
	ingestErr  error
	rejects    string
	account    billing.LedgerAccount
	accountErr error
}

func (f *fakeLedger) Ingest(_ context.Context, events []billing.UsageEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ingestErr != nil {
		return f.ingestErr
	}
	for _, event := range events {
		if event.TransactionID == f.rejects {
			return errors.New("invalid event")
		}
	}
	f.ingested = append(f.ingested, events...)
	return nil
}

func (f *fakeLedger) Account(context.Context, string, string) (billing.LedgerAccount, error) {
	return f.account, f.accountErr
}

func exportBatch() storage.BillingExportBatch {
	billable := measurement("email_sent_count", "count")
	billable.UsageID = "usage-billable"
	operational := measurement("inbox_read_count", "count")
	operational.UsageID = "usage-operational"
	return storage.BillingExportBatch{LeaseToken: "lease", Items: []storage.BillingExport{billable, operational}}
}

func TestExportOnceDeliversBillableAndSkipsTheRest(t *testing.T) {
	store := &fakeExportStore{batch: exportBatch(), settled: map[string][]string{}}
	ledger := &fakeLedger{}
	more, err := NewExporter(store, ledger, quiet).ExportOnce(context.Background())
	if err != nil || more {
		t.Fatalf("more=%v err=%v", more, err)
	}
	if len(ledger.ingested) != 1 || ledger.ingested[0].TransactionID != transactionID("usage-billable") {
		t.Fatalf("ingested=%+v", ledger.ingested)
	}
	if got := store.settled["delivered:"]; len(got) != 1 || got[0] != "usage-billable" {
		t.Fatalf("delivered=%v", got)
	}
	if got := store.settled["skipped:operational_meter"]; len(got) != 1 || got[0] != "usage-operational" {
		t.Fatalf("skipped=%v", store.settled)
	}
	if len(store.exported) != 1 || store.exported[0] != "org-1" {
		t.Fatalf("exported orgs=%v", store.exported)
	}
}

func TestExportOnceRetriesTheBatchWhenIngestFails(t *testing.T) {
	store := &fakeExportStore{batch: exportBatch(), settled: map[string][]string{}}
	ledger := &fakeLedger{ingestErr: errors.New("metronome down")}
	if _, err := NewExporter(store, ledger, quiet).ExportOnce(context.Background()); err == nil {
		t.Fatal("ingest failure was swallowed")
	}
	if len(store.retried) != 1 || store.retried[0] != "usage-billable" {
		t.Fatalf("retried=%v", store.retried)
	}
	if len(store.settled["delivered:"]) != 0 || len(store.exported) != 0 {
		t.Fatal("undelivered usage was marked delivered")
	}
}

type fakeSyncStore struct {
	targets  []storage.BillingSyncTarget
	recorded map[string]storage.BillingSnapshot
	// balances holds balance-only writes made while Stripe was failing.
	balances map[string]storage.BillingSnapshot
	failed   map[string]string
	pending  []string
	settled  map[string]string
}

func (f *fakeSyncStore) ListPendingTopUps(context.Context, string) ([]string, error) {
	return f.pending, nil
}

func (f *fakeSyncStore) UpdateBillingCommand(_ context.Context, id, state string, _ json.RawMessage) error {
	if f.settled == nil {
		f.settled = map[string]string{}
	}
	f.settled[id] = state
	return nil
}

func (f *fakeSyncStore) ClaimBillingSyncs(context.Context, int32) ([]storage.BillingSyncTarget, error) {
	return f.targets, nil
}

func (f *fakeSyncStore) RecordBillingSync(_ context.Context, org string, snap storage.BillingSnapshot) error {
	f.recorded[org] = snap
	return nil
}

func (f *fakeSyncStore) RecordBillingBalance(_ context.Context, org string, snap storage.BillingSnapshot, code string) error {
	if f.balances == nil {
		f.balances = map[string]storage.BillingSnapshot{}
	}
	f.balances[org] = snap
	f.failed[org] = code
	return nil
}

func (f *fakeSyncStore) RecordBillingSyncFailure(_ context.Context, org, code string) error {
	f.failed[org] = code
	return nil
}

type fakePayments struct {
	billing.Payments
	account   billing.PaymentAccount
	err       error
	topUps    map[string]string
	topUpErrs map[string]error
}

func (f *fakePayments) TopUpStatus(_ context.Context, _, id string) (string, error) {
	if err, ok := f.topUpErrs[id]; ok {
		return "", err
	}
	if status, ok := f.topUps[id]; ok {
		return status, nil
	}
	return billing.PaymentPending, nil
}

func (f *fakePayments) Account(context.Context, string) (billing.PaymentAccount, error) {
	return f.account, f.err
}

func TestSyncOnceCopiesProviderState(t *testing.T) {
	end := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	store := &fakeSyncStore{
		targets:  []storage.BillingSyncTarget{{OrgID: "org-1", MetronomeCustomerID: "m", StripeCustomerID: "s", ContractID: "c"}},
		recorded: map[string]storage.BillingSnapshot{}, failed: map[string]string{},
	}
	ledger := &fakeLedger{account: billing.LedgerAccount{BalanceCents: "-12.5", PeriodEndsAt: &end}}
	payments := &fakePayments{account: billing.PaymentAccount{PaymentMethod: true, Delinquent: true}}
	if _, err := NewSyncer(store, ledger, payments, quiet).SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := store.recorded["org-1"]
	if got.BalanceCents != "-12.5" || !got.Delinquent || !got.PaymentMethod || got.PeriodEndsAt == nil || !got.PeriodEndsAt.Equal(end) {
		t.Fatalf("snapshot=%+v", got)
	}
}

// A Stripe outage must not freeze the balance: Metronome's read is saved, and
// only the card and delinquency flags keep their last good values.
func TestSyncOnceKeepsTheBalanceFreshWhenStripeFails(t *testing.T) {
	cases := []struct {
		name     string
		payments *fakePayments
	}{
		{name: "account read fails", payments: &fakePayments{err: errors.New("stripe down")}},
		{name: "a top-up lookup fails", payments: &fakePayments{topUpErrs: map[string]error{"bc_gone": errors.New("no such invoice")}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeSyncStore{
				targets:  []storage.BillingSyncTarget{{OrgID: "org-1", MetronomeCustomerID: "m", StripeCustomerID: "s"}},
				recorded: map[string]storage.BillingSnapshot{}, failed: map[string]string{},
				pending: []string{"bc_gone"},
			}
			ledger := &fakeLedger{account: billing.LedgerAccount{BalanceCents: "500"}}
			if _, err := NewSyncer(store, ledger, tc.payments, quiet).SyncOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, full := store.recorded["org-1"]; full {
				t.Fatal("a sync with a Stripe failure overwrote the card and delinquency flags")
			}
			if store.balances["org-1"].BalanceCents != "500" || store.failed["org-1"] != "stripe_unavailable" {
				t.Fatalf("balances=%v failed=%v", store.balances, store.failed)
			}
		})
	}
}

func TestSyncOnceKeepsLastSnapshotWhenMetronomeFails(t *testing.T) {
	store := &fakeSyncStore{
		targets:  []storage.BillingSyncTarget{{OrgID: "org-1", MetronomeCustomerID: "m", StripeCustomerID: "s"}},
		recorded: map[string]storage.BillingSnapshot{}, failed: map[string]string{},
	}
	ledger := &fakeLedger{accountErr: errors.New("metronome down")}
	if _, err := NewSyncer(store, ledger, &fakePayments{}, quiet).SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.recorded) != 0 || len(store.balances) != 0 || store.failed["org-1"] != "metronome_unavailable" {
		t.Fatalf("recorded=%v balances=%v failed=%v", store.recorded, store.balances, store.failed)
	}
}

func TestSyncOnceSettlesOtherTopUpsPastOneStripeCannotFind(t *testing.T) {
	store := &fakeSyncStore{
		targets:  []storage.BillingSyncTarget{{OrgID: "org-1", MetronomeCustomerID: "m", StripeCustomerID: "s"}},
		recorded: map[string]storage.BillingSnapshot{}, failed: map[string]string{},
		pending: []string{"bc_gone", "bc_paid"},
	}
	payments := &fakePayments{
		topUps:    map[string]string{"bc_paid": billing.PaymentPaid},
		topUpErrs: map[string]error{"bc_gone": errors.New("no such invoice")},
	}
	if _, err := NewSyncer(store, &fakeLedger{}, payments, quiet).SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.settled["bc_paid"] != storage.BillingCommandSucceeded {
		t.Fatalf("settled=%v", store.settled)
	}
}

type fakeResumeStore struct {
	paused []storage.BillingPausedMandate
}

func (f *fakeResumeStore) ListBillingResumableMandates(context.Context, int32) ([]storage.BillingPausedMandate, error) {
	return f.paused, nil
}

type fakeResumer struct {
	resumed []string
	errs    map[string]error
}

func (f *fakeResumer) ResumeMandate(_ context.Context, _, _, id, reason string) (storage.Mandate, error) {
	if err := f.errs[id]; err != nil {
		return storage.Mandate{}, err
	}
	f.resumed = append(f.resumed, id+":"+reason)
	return storage.Mandate{}, nil
}

func TestResumeSweepResumesBillingPausedMandates(t *testing.T) {
	store := &fakeResumeStore{paused: []storage.BillingPausedMandate{
		{ID: "man_a", OrgID: "org-1", Mode: "live"},
		{ID: "man_raced", OrgID: "org-1", Mode: "live"},
		{ID: "man_b", OrgID: "org-2", Mode: "live"},
	}}
	resumer := &fakeResumer{errs: map[string]error{
		"man_raced": &ontology.Error{Code: ontology.CodeInvalidState, Msg: "already resumed"},
	}}
	if _, err := NewResumeSweep(store, resumer, quiet).SweepOnce(context.Background()); err != nil {
		t.Fatalf("a mandate resumed elsewhere failed the pass: %v", err)
	}
	if want := []string{"man_a:billing restored", "man_b:billing restored"}; !slices.Equal(resumer.resumed, want) {
		t.Fatalf("resumed=%v, want %v", resumer.resumed, want)
	}

	resumer.errs["man_b"] = errors.New("scheduler down")
	if _, err := NewResumeSweep(store, resumer, quiet).SweepOnce(context.Background()); err == nil {
		t.Fatal("a failed resume was not reported for retry")
	}
}

type fakeStopStore struct{ ids []string }

func (f *fakeStopStore) ListBlockedLiveOperations(context.Context, int32) ([]string, error) {
	return f.ids, nil
}

type fakeCanceler struct {
	mu       sync.Mutex
	canceled []string
}

func (f *fakeCanceler) Cancel(_ context.Context, id string) (storage.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.canceled = append(f.canceled, id)
	return storage.Operation{}, nil
}

func TestStopSweepCancelsBlockedOperations(t *testing.T) {
	canceler := &fakeCanceler{}
	if _, err := NewStopSweep(&fakeStopStore{ids: []string{"op-1", "op-2"}}, canceler, quiet).SweepOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(canceler.canceled) != 2 {
		t.Fatalf("canceled=%v", canceler.canceled)
	}
}

func TestLoopStopJoinsItsGoroutine(t *testing.T) {
	passes := make(chan struct{}, 16)
	l := &loop{name: "test", interval: time.Millisecond, timeout: time.Second, log: quiet, pass: func(context.Context) (bool, error) {
		select {
		case passes <- struct{}{}:
		default:
		}
		return false, nil
	}}
	l.Start()
	<-passes
	l.Stop()
	select {
	case <-l.done:
	default:
		t.Fatal("Stop returned before the worker goroutine exited")
	}
	l.Start() // A stopped loop stays stopped.
	if l.done == nil {
		t.Fatal("unexpected state")
	}
}

func TestExportOnceIsolatesARejectedEvent(t *testing.T) {
	first := measurement("email_sent_count", "count")
	first.UsageID = "usage-good-1"
	bad := measurement("email_sent_count", "count")
	bad.UsageID = "usage-bad"
	last := measurement("email_sent_count", "count")
	last.UsageID = "usage-good-2"
	store := &fakeExportStore{batch: storage.BillingExportBatch{LeaseToken: "lease", Items: []storage.BillingExport{first, bad, last}}, settled: map[string][]string{}}
	ledger := &fakeLedger{rejects: transactionID("usage-bad")}
	if _, err := NewExporter(store, ledger, quiet).ExportOnce(context.Background()); err == nil {
		t.Fatal("the rejected event was not reported")
	}
	if got := store.settled["delivered:"]; len(got) != 2 {
		t.Fatalf("delivered=%v", got)
	}
	if len(store.retried) != 1 || store.retried[0] != "usage-bad" {
		t.Fatalf("retried=%v", store.retried)
	}
}

func TestSyncOnceSettlesTopUpsWhoseWebhookWasLost(t *testing.T) {
	store := &fakeSyncStore{
		targets:  []storage.BillingSyncTarget{{OrgID: "org-1", MetronomeCustomerID: "m", StripeCustomerID: "s"}},
		recorded: map[string]storage.BillingSnapshot{}, failed: map[string]string{},
		pending: []string{"bc_paid", "bc_declined", "bc_waiting"},
	}
	payments := &fakePayments{topUps: map[string]string{"bc_paid": billing.PaymentPaid, "bc_declined": billing.PaymentFailed}}
	if _, err := NewSyncer(store, &fakeLedger{}, payments, quiet).SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.settled["bc_paid"] != storage.BillingCommandSucceeded || store.settled["bc_declined"] != storage.BillingCommandFailed {
		t.Fatalf("settled=%v", store.settled)
	}
	if _, touched := store.settled["bc_waiting"]; touched {
		t.Fatal("an unsettled invoice changed the top-up")
	}
}

type fakeRentalStore struct {
	numbers  []storage.BillableNumber
	plans    map[string]billingplan.Name
	recorded []storage.UsageRecord
}

func (f *fakeRentalStore) ListBillableNumbers(context.Context) ([]storage.BillableNumber, error) {
	return f.numbers, nil
}

func (f *fakeRentalStore) GetPlanEntitlement(_ context.Context, org string) (storage.PlanEntitlement, error) {
	name, ok := f.plans[org]
	if !ok {
		return storage.PlanEntitlement{}, storage.ErrNotFound
	}
	limits, err := billingplan.Standard(name)
	return storage.PlanEntitlement{Plan: name, Limits: limits}, err
}

func (f *fakeRentalStore) RecordUsage(_ context.Context, u storage.UsageRecord) error {
	f.recorded = append(f.recorded, u)
	return nil
}

func TestRentalsChargeOnlyAdditionalNumbersForTheCurrentMonth(t *testing.T) {
	enrolled := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	store := &fakeRentalStore{
		plans: map[string]billingplan.Name{"org-1": billingplan.Developer},
		numbers: []storage.BillableNumber{
			{ResourceID: "mr_included", OrgID: "org-1", CreatedAt: enrolled, UsageStartedAt: enrolled},
			{ResourceID: "mr_extra", OrgID: "org-1", CreatedAt: time.Date(2026, 1, 31, 9, 0, 0, 0, time.UTC), UsageStartedAt: enrolled},
		},
	}
	rentals := NewRentals(store, quiet)
	rentals.now = func() time.Time { return time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC) }
	if _, err := rentals.MeterOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.recorded) != 1 {
		t.Fatalf("recorded=%+v", store.recorded)
	}
	got := store.recorded[0]
	// Held since January 31: the second month began February 28.
	if got.MeasurementID != "number:mr_extra:1" || !got.At.Equal(time.Date(2026, 2, 28, 9, 0, 0, 0, time.UTC)) || got.Meter != "additional_us_number_periods" {
		t.Fatalf("usage=%+v", got)
	}
}

func TestToEventPricesTheRequestedModel(t *testing.T) {
	item := measurement("model_output_tokens", "token")
	item.Dimensions["model"] = json.RawMessage(`"claude-sonnet-4-5-20250929"`)
	item.Dimensions["requested_model"] = json.RawMessage(`"claude-sonnet-4-5"`)
	event, reason := toEvent(item)
	if reason != "" || event.Properties["model"] != "claude-sonnet-4-5" {
		t.Fatalf("model=%v reason=%q", event.Properties["model"], reason)
	}
}
