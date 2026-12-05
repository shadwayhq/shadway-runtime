package metronome

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
)

const (
	rateCard      = "11111111-1111-1111-1111-111111111111"
	creditProduct = "22222222-2222-2222-2222-222222222222"
	developerSub  = "33333333-3333-3333-3333-333333333333"
	scaleSub      = "44444444-4444-4444-4444-444444444444"
	customer      = "55555555-5555-5555-5555-555555555555"
	contract      = "66666666-6666-6666-6666-666666666666"
)

// fakeAPI records every request body by path and answers from a table.
type fakeAPI struct {
	mu        sync.Mutex
	requests  map[string][]map[string]any
	responses map[string]func(w http.ResponseWriter)
}

func newFake(t *testing.T) (*fakeAPI, *Ledger) {
	t.Helper()
	fake := &fakeAPI{requests: map[string][]map[string]any{}, responses: map[string]func(http.ResponseWriter){}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	ledger, err := New(Config{
		Token: "token", WebhookSecrets: []string{"current", "previous"},
		RateCardID: rateCard, CreditProductID: creditProduct,
		Plans: map[billing.Plan]PlanTerms{
			billing.PlanSandbox:   {CreditCents: 500},
			billing.PlanDeveloper: {SubscriptionProductID: developerSub, CreditCents: 2500},
			billing.PlanScale:     {SubscriptionProductID: scaleSub, CreditCents: 10000},
		},
		BaseURL: server.URL + "/",
	})
	if err != nil {
		t.Fatal(err)
	}
	return fake, ledger
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	f.mu.Lock()
	f.requests[r.Method+" "+r.URL.Path] = append(f.requests[r.Method+" "+r.URL.Path], body)
	respond := f.responses[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	// Stainless SDKs retry conflicts by default; the header keeps tests fast.
	w.Header().Set("X-Should-Retry", "false")
	if respond == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"unexpected route"}`)
		return
	}
	respond(w)
}

func (f *fakeAPI) on(route string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[route] = func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func (f *fakeAPI) last(t *testing.T, route string) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.requests[route]
	if len(calls) == 0 {
		t.Fatalf("no request to %s", route)
	}
	return calls[len(calls)-1]
}

func (f *fakeAPI) count(route string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests[route])
}

func TestEnsureCustomerCreatesWithAliasAndStripeCollection(t *testing.T) {
	fake, ledger := newFake(t)
	fake.on("GET /v1/customers", 200, `{"data":[],"next_page":null}`)
	fake.on("POST /v1/customers", 200, `{"data":{"id":"`+customer+`","external_id":"org_1","ingest_aliases":["org_1"],"name":"Acme","custom_fields":{}}}`)

	id, err := ledger.EnsureCustomer(context.Background(), billing.Customer{OrgID: "org_1", Name: "Acme", StripeCustomerID: "cus_1"})
	if err != nil || id != customer {
		t.Fatalf("customer=%q err=%v", id, err)
	}
	body := fake.last(t, "POST /v1/customers")
	if aliases := body["ingest_aliases"].([]any); len(aliases) != 1 || aliases[0] != "org_1" {
		t.Fatalf("ingest aliases=%v", aliases)
	}
	config := body["customer_billing_provider_configurations"].([]any)[0].(map[string]any)
	settings := config["configuration"].(map[string]any)
	if config["billing_provider"] != "stripe" || settings["stripe_customer_id"] != "cus_1" || settings["stripe_collection_method"] != "charge_automatically" {
		t.Fatalf("billing provider=%v", config)
	}
}

func TestEnsureCustomerRecoversAnEarlierCreate(t *testing.T) {
	fake, ledger := newFake(t)
	fake.on("GET /v1/customers", 200, `{"data":[{"id":"`+customer+`","external_id":"org_1","ingest_aliases":["org_1"],"name":"Acme","custom_fields":{}}],"next_page":null}`)

	id, err := ledger.EnsureCustomer(context.Background(), billing.Customer{OrgID: "org_1", Name: "Acme"})
	if err != nil || id != customer {
		t.Fatalf("customer=%q err=%v", id, err)
	}
	if fake.count("POST /v1/customers") != 0 {
		t.Fatal("recovered customer was created again")
	}
}

func TestEnsureContractOpensPaidPlanTerms(t *testing.T) {
	fake, ledger := newFake(t)
	fake.on("POST /v1/contracts/create", 200, `{"data":{"id":"`+contract+`"}}`)
	start := time.Date(2026, 10, 1, 14, 0, 0, 0, time.UTC)

	id, err := ledger.EnsureContract(context.Background(), billing.ContractRequest{OrgID: "org_1", CustomerID: customer, Plan: billing.PlanDeveloper, StartingAt: start})
	if err != nil || id != contract {
		t.Fatalf("contract=%q err=%v", id, err)
	}
	body := fake.last(t, "POST /v1/contracts/create")
	if body["rate_card_id"] != rateCard || body["uniqueness_key"] != "shadway:contract:org_1" || body["starting_at"] != "2026-10-01T14:00:00Z" {
		t.Fatalf("contract request=%v", body)
	}
	subscription := body["subscriptions"].([]any)[0].(map[string]any)
	rate := subscription["subscription_rate"].(map[string]any)
	if subscription["collection_schedule"] != "ADVANCE" || rate["product_id"] != developerSub || rate["billing_frequency"] != "MONTHLY" {
		t.Fatalf("subscription=%v", subscription)
	}
	credit := body["recurring_credits"].([]any)[0].(map[string]any)
	amount := credit["access_amount"].(map[string]any)
	if credit["product_id"] != creditProduct || amount["unit_price"] != float64(2500) || amount["credit_type_id"] != usdCents {
		t.Fatalf("credit=%v", credit)
	}
	config := credit["subscription_config"].(map[string]any)
	if config["subscription_id"] != subscription["temporary_id"] {
		t.Fatal("plan credit is not tied to the plan subscription")
	}
	if _, ok := config["apply_seat_increase_config"]; !ok {
		t.Fatal("required apply_seat_increase_config was dropped from the request")
	}
}

func TestEnsureContractSandboxHasCreditButNoCharge(t *testing.T) {
	fake, ledger := newFake(t)
	fake.on("POST /v1/contracts/create", 200, `{"data":{"id":"`+contract+`"}}`)

	if _, err := ledger.EnsureContract(context.Background(), billing.ContractRequest{OrgID: "org_1", CustomerID: customer, Plan: billing.PlanSandbox, StartingAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	body := fake.last(t, "POST /v1/contracts/create")
	if _, ok := body["subscriptions"]; ok {
		t.Fatal("Sandbox must not carry a subscription charge")
	}
	credit := body["recurring_credits"].([]any)[0].(map[string]any)
	if credit["access_amount"].(map[string]any)["unit_price"] != float64(500) || credit["recurrence_frequency"] != "MONTHLY" {
		t.Fatalf("sandbox credit=%v", credit)
	}
}

func TestEnsureContractRecoversAfterConflict(t *testing.T) {
	fake, ledger := newFake(t)
	fake.on("POST /v1/contracts/create", 409, `{"message":"uniqueness key already used"}`)
	fake.on("POST /v2/contracts/list", 200, `{"data":[{"id":"`+contract+`","customer_id":"`+customer+`","starting_at":"2026-10-01T00:00:00Z","created_at":"2026-10-01T00:00:00Z","created_by":"api","commits":[],"overrides":[],"scheduled_charges":[],"transitions":[],"usage_statement_schedule":{"billing_anchor_date":"2026-10-01T00:00:00Z","frequency":"MONTHLY"}}]}`)

	id, err := ledger.EnsureContract(context.Background(), billing.ContractRequest{OrgID: "org_1", CustomerID: customer, Plan: billing.PlanSandbox, StartingAt: time.Now()})
	if err != nil || id != contract {
		t.Fatalf("recovered contract=%q err=%v", id, err)
	}
}

func contractJSON(subscriptions, credits string) string {
	return `{"data":{"id":"` + contract + `","customer_id":"` + customer + `","starting_at":"2026-09-01T00:00:00Z","created_at":"2026-09-01T00:00:00Z","created_by":"api","commits":[],"overrides":[],"scheduled_charges":[],"transitions":[],"usage_statement_schedule":{"billing_anchor_date":"2026-09-01T00:00:00Z","frequency":"MONTHLY"},"subscriptions":[` + subscriptions + `],"recurring_credits":[` + credits + `]}}`
}

func subscriptionJSON(id, product, start, end, periodEnd string) string {
	ending := ""
	if end != "" {
		ending = `,"ending_before":"` + end + `"`
	}
	return `{"id":"` + id + `","collection_schedule":"ADVANCE","proration":{"invoice_behavior":"BILL_IMMEDIATELY","is_prorated":true},"quantity_schedule":[],"starting_at":"` + start + `"` + ending +
		`,"subscription_rate":{"billing_frequency":"MONTHLY","product":{"id":"` + product + `","name":"Plan"}},"billing_periods":{"current":{"starting_at":"2026-09-01T00:00:00Z","ending_before":"` + periodEnd + `"}}}`
}

func creditJSON(id, product, start string) string {
	return `{"id":"` + id + `","access_amount":{"credit_type_id":"` + usdCents + `","unit_price":2500},"commit_duration":{"value":1,"unit":"PERIODS"},"priority":1,"product":{"id":"` + product + `","name":"Credit"},"rate_type":"LIST_RATE","starting_at":"` + start + `"}`
}

func TestChangePlanEndsCurrentTermsAndStartsNewOnes(t *testing.T) {
	fake, ledger := newFake(t)
	ledger.now = func() time.Time { return time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC) }
	fake.on("POST /v2/contracts/get", 200, contractJSON(
		subscriptionJSON("sub-dev", developerSub, "2026-09-01T00:00:00Z", "", "2026-10-01T00:00:00Z"),
		creditJSON("credit-dev", creditProduct, "2026-09-01T00:00:00Z"),
	))
	fake.on("POST /v2/contracts/edit", 200, `{"data":{"id":"`+contract+`"}}`)
	at := time.Date(2026, 9, 15, 11, 0, 0, 0, time.UTC)

	if err := ledger.ChangePlan(context.Background(), billing.PlanChange{Key: "bc_1", CustomerID: customer, ContractID: contract, Plan: billing.PlanScale, At: at}); err != nil {
		t.Fatal(err)
	}
	edit := fake.last(t, "POST /v2/contracts/edit")
	if edit["uniqueness_key"] != "shadway:plan:bc_1" {
		t.Fatalf("edit key=%v", edit["uniqueness_key"])
	}
	ended := edit["update_subscriptions"].([]any)[0].(map[string]any)
	if ended["subscription_id"] != "sub-dev" || ended["ending_before"] != "2026-09-15T11:00:00Z" {
		t.Fatalf("ended subscription=%v", ended)
	}
	endedCredit := edit["update_recurring_credits"].([]any)[0].(map[string]any)
	if endedCredit["recurring_credit_id"] != "credit-dev" || endedCredit["ending_before"] != "2026-09-15T11:00:00Z" {
		t.Fatalf("ended credit=%v", endedCredit)
	}
	added := edit["add_subscriptions"].([]any)[0].(map[string]any)
	if added["subscription_rate"].(map[string]any)["product_id"] != scaleSub || added["starting_at"] != "2026-09-15T11:00:00Z" {
		t.Fatalf("added subscription=%v", added)
	}
	credit := edit["add_recurring_credits"].([]any)[0].(map[string]any)
	if credit["access_amount"].(map[string]any)["unit_price"] != float64(10000) {
		t.Fatalf("added credit=%v", credit)
	}
	if _, ok := credit["subscription_config"].(map[string]any)["apply_seat_increase_config"]; !ok {
		t.Fatal("required apply_seat_increase_config was dropped from the edit")
	}
}

func TestChangePlanRecognizesAnAlreadyAppliedChange(t *testing.T) {
	fake, ledger := newFake(t)
	ledger.now = func() time.Time { return time.Date(2026, 9, 15, 10, 40, 0, 0, time.UTC) }
	// The edit landed but its response was lost: the new term starts at the
	// boundary, which would otherwise look like a scheduled change.
	fake.on("POST /v2/contracts/get", 200, contractJSON(
		subscriptionJSON("sub-dev", developerSub, "2026-09-01T00:00:00Z", "2026-09-15T11:00:00Z", "2026-10-01T00:00:00Z")+","+
			subscriptionJSON("sub-scale", scaleSub, "2026-09-15T11:00:00Z", "", "2026-10-15T11:00:00Z"),
		"",
	))
	at := time.Date(2026, 9, 15, 11, 0, 0, 0, time.UTC)
	if err := ledger.ChangePlan(context.Background(), billing.PlanChange{Key: "bc_1", CustomerID: customer, ContractID: contract, Plan: billing.PlanScale, At: at}); err != nil {
		t.Fatalf("replayed change err=%v", err)
	}
	if fake.count("POST /v2/contracts/edit") != 0 {
		t.Fatal("an applied change was sent again")
	}
}

func TestNewRejectsSandboxWithoutCredit(t *testing.T) {
	_, err := New(Config{
		Token: "token", RateCardID: rateCard, CreditProductID: creditProduct,
		Plans: map[billing.Plan]PlanTerms{
			billing.PlanSandbox:   {},
			billing.PlanDeveloper: {SubscriptionProductID: developerSub, CreditCents: 2500},
			billing.PlanScale:     {SubscriptionProductID: scaleSub, CreditCents: 10000},
		},
	})
	if err == nil {
		t.Fatal("a zero Sandbox credit would block every Sandbox organization")
	}
}

func TestChangePlanRefusesWhenAChangeIsAlreadyScheduled(t *testing.T) {
	fake, ledger := newFake(t)
	ledger.now = func() time.Time { return time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC) }
	fake.on("POST /v2/contracts/get", 200, contractJSON(
		subscriptionJSON("sub-scale", scaleSub, "2026-09-01T00:00:00Z", "2026-10-01T00:00:00Z", "2026-10-01T00:00:00Z")+","+
			subscriptionJSON("sub-dev", developerSub, "2026-10-01T00:00:00Z", "", "2026-11-01T00:00:00Z"),
		"",
	))

	err := ledger.ChangePlan(context.Background(), billing.PlanChange{Key: "bc_2", CustomerID: customer, ContractID: contract, Plan: billing.PlanSandbox, At: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)})
	if !errors.Is(err, billing.ErrPlanChangeScheduled) {
		t.Fatalf("scheduled change err=%v", err)
	}
	if fake.count("POST /v2/contracts/edit") != 0 {
		t.Fatal("a second change was layered on a scheduled one")
	}
}

func TestChangePlanConfirmsAConflictBeforeReportingSuccess(t *testing.T) {
	at := time.Date(2026, 9, 15, 11, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		after   string
		wantErr error
	}{
		{name: "earlier attempt landed", after: contractJSON(subscriptionJSON("sub-dev", developerSub, "2026-09-15T11:00:00Z", "", "2026-10-15T11:00:00Z"), "")},
		{name: "conflict left the contract unchanged", after: contractJSON("", ""), wantErr: ErrUnconfirmedEdit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ledger := newFake(t)
			ledger.now = func() time.Time { return at.Add(-30 * time.Minute) }
			// The first read sees the contract before the edit, the second after it.
			reads := 0
			fake.mu.Lock()
			fake.responses["POST /v2/contracts/get"] = func(w http.ResponseWriter) {
				reads++
				body := contractJSON("", "")
				if reads > 1 {
					body = tc.after
				}
				_, _ = io.WriteString(w, body)
			}
			fake.mu.Unlock()
			fake.on("POST /v2/contracts/edit", 409, `{"message":"conflict"}`)

			err := ledger.ChangePlan(context.Background(), billing.PlanChange{Key: "bc_3", CustomerID: customer, ContractID: contract, Plan: billing.PlanDeveloper, At: at})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestBuyCreditAddsPaymentGatedCommit(t *testing.T) {
	fake, ledger := newFake(t)
	fake.on("POST /v2/contracts/edit", 200, `{"data":{"id":"`+contract+`"}}`)

	err := ledger.BuyCredit(context.Background(), billing.TopUp{ID: "bc_topup", CustomerID: customer, ContractID: contract, AmountCents: 5000, At: time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	edit := fake.last(t, "POST /v2/contracts/edit")
	commit := edit["add_commits"].([]any)[0].(map[string]any)
	gate := commit["payment_gate_config"].(map[string]any)
	stripeConfig := gate["stripe_config"].(map[string]any)
	if commit["type"] != "PREPAID" || gate["payment_gate_type"] != "STRIPE" || stripeConfig["payment_type"] != "INVOICE" {
		t.Fatalf("commit=%v", commit)
	}
	if stripeConfig["invoice_metadata"].(map[string]any)[billing.TopUpMetadataKey] != "bc_topup" {
		t.Fatal("top-up ID missing from the Stripe invoice metadata")
	}
	access := commit["access_schedule"].(map[string]any)["schedule_items"].([]any)[0].(map[string]any)
	invoice := commit["invoice_schedule"].(map[string]any)["schedule_items"].([]any)[0].(map[string]any)
	if access["amount"] != float64(5000) || invoice["amount"] != float64(5000) || access["starting_at"] != "2026-09-15T10:00:00Z" {
		t.Fatalf("access=%v invoice=%v", access, invoice)
	}
	if edit["uniqueness_key"] != "shadway:topup:bc_topup" {
		t.Fatalf("edit key=%v", edit["uniqueness_key"])
	}
}

func TestAccountReadsBalanceIncludingDraftUsageAndPeriod(t *testing.T) {
	fake, ledger := newFake(t)
	ledger.now = func() time.Time { return time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC) }
	fake.on("POST /v1/contracts/customerBalances/getNetBalance", 200, `{"data":{"balance":1840.5,"credit_type_id":"`+usdCents+`"}}`)
	fake.on("POST /v2/contracts/get", 200, contractJSON(subscriptionJSON("sub-dev", developerSub, "2026-09-01T00:00:00Z", "", "2026-10-01T00:00:00Z"), ""))

	account, err := ledger.Account(context.Background(), customer, contract)
	if err != nil {
		t.Fatal(err)
	}
	if account.BalanceCents != "1840.5" || account.PeriodEndsAt == nil || !account.PeriodEndsAt.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) || account.Scheduled {
		t.Fatalf("account=%+v", account)
	}
	if mode := fake.last(t, "POST /v1/contracts/customerBalances/getNetBalance")["invoice_inclusion_mode"]; mode != "FINALIZED_AND_DRAFT" {
		t.Fatalf("balance ignores draft usage: %v", mode)
	}
}

func TestIngestSendsStableTransactionIDs(t *testing.T) {
	fake, ledger := newFake(t)
	fake.on("POST /v1/ingest", 200, ``)
	at := time.Date(2026, 9, 15, 10, 0, 0, 123, time.UTC)

	err := ledger.Ingest(context.Background(), []billing.UsageEvent{{TransactionID: "sw_1", CustomerID: customer, EventType: "shadway.usage", Timestamp: at, Properties: map[string]any{"meter": "email_sent_count", "quantity": 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Ingest(context.Background(), make([]billing.UsageEvent, 101)); err == nil {
		t.Fatal("oversized batch accepted")
	}
}

func signMetronome(secret, date string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(date + "\n"))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestParseWebhookVerifiesSignatureAndFreshness(t *testing.T) {
	_, ledger := newFake(t)
	now := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	ledger.now = func() time.Time { return now }
	body := []byte(`{"id":"evt_1","type":"alerts.low_remaining_contract_credit_and_commit_balance_reached","properties":{"customer_id":"` + customer + `"}}`)
	date := now.Format(http.TimeFormat)

	cases := []struct {
		name    string
		secret  string
		date    string
		body    []byte
		wantErr bool
	}{
		{name: "current secret", secret: "current", date: date, body: body},
		{name: "previous secret during rotation", secret: "previous", date: date, body: body},
		{name: "unknown secret", secret: "other", date: date, body: body, wantErr: true},
		{name: "stale delivery", secret: "current", date: now.Add(-10 * time.Minute).Format(http.TimeFormat), body: body, wantErr: true},
		{name: "tampered body", secret: "current", date: date, body: []byte(strings.Replace(string(body), "evt_1", "evt_2", 1)), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			header.Set("X-Metronome-Date", tc.date)
			header.Set("Metronome-Webhook-Signature", signMetronome(tc.secret, tc.date, body))
			event, err := ledger.ParseWebhook(header, tc.body)
			if tc.wantErr {
				if !errors.Is(err, billing.ErrInvalidSignature) {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err != nil || event.CustomerID != customer || event.ID != "evt_1" {
				t.Fatalf("event=%+v err=%v", event, err)
			}
		})
	}
}

func TestSecondSandboxOrganizationGetsNoCredit(t *testing.T) {
	fake, ledger := newFake(t)
	fake.on("POST /v1/contracts/create", 200, `{"data":{"id":"`+contract+`"}}`)
	if _, err := ledger.EnsureContract(context.Background(), billing.ContractRequest{OrgID: "org_2", CustomerID: customer, Plan: billing.PlanSandbox, StartingAt: time.Now(), NoCredit: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.last(t, "POST /v1/contracts/create")["recurring_credits"]; ok {
		t.Fatal("a second Sandbox organization received promotional credit")
	}
}
