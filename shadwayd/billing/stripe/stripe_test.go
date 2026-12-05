package stripe

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/stripe/stripe-go/v86/webhook"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
)

// fakeStripe records form-encoded requests by route and answers from a table.
type fakeStripe struct {
	mu        sync.Mutex
	requests  map[string][]url.Values
	responses map[string]string
}

func newFake(t *testing.T) (*fakeStripe, *Payments) {
	t.Helper()
	fake := &fakeStripe{requests: map[string][]url.Values{}, responses: map[string]string{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	payments, err := New(Config{
		SecretKey: "sk_test_123", WebhookSecrets: []string{"whsec_current", "whsec_previous"},
		SuccessURL: "https://app.example.com/billing?setup=complete", CancelURL: "https://app.example.com/billing?setup=canceled",
		ReturnURL: "https://app.example.com/billing", BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return fake, payments
}

func (f *fakeStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(raw))
	for key, values := range r.URL.Query() {
		form[key] = values
	}
	route := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.requests[route] = append(f.requests[route], form)
	body, ok := f.responses[route]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"unexpected route"}}`)
		return
	}
	_, _ = io.WriteString(w, body)
}

func (f *fakeStripe) on(route, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[route] = body
}

func (f *fakeStripe) last(t *testing.T, route string) url.Values {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.requests[route]
	if len(calls) == 0 {
		t.Fatalf("no request to %s", route)
	}
	return calls[len(calls)-1]
}

func (f *fakeStripe) count(route string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests[route])
}

func TestEnsureCustomerTagsOrganization(t *testing.T) {
	fake, payments := newFake(t)
	fake.on("POST /v1/customers", `{"id":"cus_1","object":"customer"}`)

	id, err := payments.EnsureCustomer(context.Background(), billing.Customer{OrgID: "org_1", Name: "Acme"})
	if err != nil || id != "cus_1" {
		t.Fatalf("customer=%q err=%v", id, err)
	}
	form := fake.last(t, "POST /v1/customers")
	if form.Get("name") != "Acme" || form.Get("metadata[shadway_org_id]") != "org_1" {
		t.Fatalf("customer request=%v", form)
	}
}

func TestAccountPromotesAttachedCardToInvoiceDefault(t *testing.T) {
	fake, payments := newFake(t)
	fake.on("GET /v1/invoices", `{"object":"list","data":[],"has_more":false,"url":"/v1/invoices"}`)
	fake.on("GET /v1/customers/cus_1", `{"id":"cus_1","object":"customer","delinquent":true,"invoice_settings":{"default_payment_method":null}}`)
	fake.on("GET /v1/payment_methods", `{"object":"list","data":[{"id":"pm_new","object":"payment_method"}],"has_more":false,"url":"/v1/payment_methods"}`)
	fake.on("POST /v1/customers/cus_1", `{"id":"cus_1","object":"customer"}`)

	account, err := payments.Account(context.Background(), "cus_1")
	if err != nil {
		t.Fatal(err)
	}
	if !account.PaymentMethod || !account.Delinquent {
		t.Fatalf("account=%+v", account)
	}
	if got := fake.last(t, "POST /v1/customers/cus_1").Get("invoice_settings[default_payment_method]"); got != "pm_new" {
		t.Fatalf("default payment method=%q", got)
	}
}

func TestAccountWithDefaultCardMakesNoWrites(t *testing.T) {
	fake, payments := newFake(t)
	fake.on("GET /v1/invoices", `{"object":"list","data":[],"has_more":false,"url":"/v1/invoices"}`)
	fake.on("GET /v1/customers/cus_1", `{"id":"cus_1","object":"customer","delinquent":false,"invoice_settings":{"default_payment_method":{"id":"pm_1","object":"payment_method"}}}`)

	account, err := payments.Account(context.Background(), "cus_1")
	if err != nil || !account.PaymentMethod || account.Delinquent {
		t.Fatalf("account=%+v err=%v", account, err)
	}
	if fake.count("POST /v1/customers/cus_1") != 0 || fake.count("GET /v1/payment_methods") != 0 {
		t.Fatal("a customer with a default card was modified")
	}
}

func TestAccountWithoutAnyCard(t *testing.T) {
	fake, payments := newFake(t)
	fake.on("GET /v1/invoices", `{"object":"list","data":[],"has_more":false,"url":"/v1/invoices"}`)
	fake.on("GET /v1/customers/cus_1", `{"id":"cus_1","object":"customer","invoice_settings":{"default_payment_method":null}}`)
	fake.on("GET /v1/payment_methods", `{"object":"list","data":[],"has_more":false,"url":"/v1/payment_methods"}`)

	account, err := payments.Account(context.Background(), "cus_1")
	if err != nil || account.PaymentMethod {
		t.Fatalf("account=%+v err=%v", account, err)
	}
}

func TestSetupURLUsesCheckoutSetupModeWithServerReturnURLs(t *testing.T) {
	fake, payments := newFake(t)
	fake.on("POST /v1/checkout/sessions", `{"id":"cs_1","object":"checkout.session","url":"https://checkout.stripe.com/c/cs_1"}`)

	link, err := payments.SetupURL(context.Background(), "cus_1")
	if err != nil || link != "https://checkout.stripe.com/c/cs_1" {
		t.Fatalf("url=%q err=%v", link, err)
	}
	form := fake.last(t, "POST /v1/checkout/sessions")
	if form.Get("mode") != "setup" || form.Get("customer") != "cus_1" || form.Get("billing_address_collection") != "required" {
		t.Fatalf("checkout request=%v", form)
	}
	if form.Get("success_url") != "https://app.example.com/billing?setup=complete" {
		t.Fatalf("success url=%q", form.Get("success_url"))
	}
}

func TestPortalURL(t *testing.T) {
	fake, payments := newFake(t)
	fake.on("POST /v1/billing_portal/sessions", `{"id":"bps_1","object":"billing_portal.session","url":"https://billing.stripe.com/p/session/1"}`)

	link, err := payments.PortalURL(context.Background(), "cus_1")
	if err != nil || link != "https://billing.stripe.com/p/session/1" {
		t.Fatalf("url=%q err=%v", link, err)
	}
	if fake.last(t, "POST /v1/billing_portal/sessions").Get("return_url") != "https://app.example.com/billing" {
		t.Fatal("portal return URL is not the configured dashboard")
	}
}

func signed(secret, body string) (http.Header, []byte) {
	payload := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: []byte(body), Secret: secret})
	header := http.Header{}
	header.Set("Stripe-Signature", payload.Header)
	return header, payload.Payload
}

func TestParseWebhook(t *testing.T) {
	_, payments := newFake(t)
	paid := `{"id":"evt_1","object":"event","api_version":"2020-08-27","type":"invoice.paid","data":{"object":{"id":"in_1","object":"invoice","customer":"cus_1","metadata":{"shadway_topup_id":"bc_topup"}}}}`
	failed := `{"id":"evt_2","object":"event","type":"invoice.payment_failed","data":{"object":{"id":"in_2","object":"invoice","customer":"cus_1","metadata":{}}}}`
	customerUpdated := `{"id":"evt_3","object":"event","type":"customer.updated","data":{"object":{"id":"cus_9","object":"customer"}}}`
	checkout := `{"id":"evt_4","object":"event","type":"checkout.session.completed","data":{"object":{"id":"cs_1","object":"checkout.session","customer":{"id":"cus_2","object":"customer"}}}}`

	cases := []struct {
		name         string
		secret       string
		body         string
		wantCustomer string
		wantTopUp    string
		wantPayment  string
		wantErr      bool
	}{
		{name: "top-up paid", secret: "whsec_current", body: paid, wantCustomer: "cus_1", wantTopUp: "bc_topup", wantPayment: billing.PaymentPaid},
		{name: "subscription invoice failed", secret: "whsec_previous", body: failed, wantCustomer: "cus_1", wantPayment: billing.PaymentFailed},
		{name: "customer object", secret: "whsec_current", body: customerUpdated, wantCustomer: "cus_9"},
		{name: "expanded customer", secret: "whsec_current", body: checkout, wantCustomer: "cus_2"},
		{name: "wrong secret", secret: "whsec_other", body: paid, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header, body := signed(tc.secret, tc.body)
			event, err := payments.ParseWebhook(header, body)
			if tc.wantErr {
				if !errors.Is(err, billing.ErrInvalidSignature) {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if event.CustomerID != tc.wantCustomer || event.TopUpID != tc.wantTopUp || event.Payment != tc.wantPayment {
				t.Fatalf("event=%+v", event)
			}
		})
	}
}

func TestAccountIsPastDueWithAFailedOpenInvoiceEvenWhenNotDelinquent(t *testing.T) {
	cases := []struct {
		name        string
		invoices    string
		wantPastDue bool
	}{
		{name: "failed subscription invoice", invoices: `[{"id":"in_1","object":"invoice","status":"open","attempt_count":2,"amount_remaining":9900,"metadata":{}}]`, wantPastDue: true},
		{name: "declined top-up only", invoices: `[{"id":"in_2","object":"invoice","status":"open","attempt_count":1,"amount_remaining":5000,"metadata":{"shadway_topup_id":"bc_1"}}]`},
		{name: "open but never attempted", invoices: `[{"id":"in_3","object":"invoice","status":"open","attempt_count":0,"amount_remaining":9900,"metadata":{}}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, payments := newFake(t)
			fake.on("GET /v1/customers/cus_1", `{"id":"cus_1","object":"customer","delinquent":false,"invoice_settings":{"default_payment_method":{"id":"pm_1","object":"payment_method"}}}`)
			fake.on("GET /v1/invoices", `{"object":"list","data":`+tc.invoices+`,"has_more":false,"url":"/v1/invoices"}`)
			account, err := payments.Account(context.Background(), "cus_1")
			if err != nil {
				t.Fatal(err)
			}
			if account.Delinquent != tc.wantPastDue {
				t.Fatalf("past due=%v, want %v", account.Delinquent, tc.wantPastDue)
			}
			if form := fake.last(t, "GET /v1/invoices"); form.Get("status") != "open" || form.Get("customer") != "cus_1" {
				t.Fatalf("invoice query=%v", form)
			}
		})
	}
}
