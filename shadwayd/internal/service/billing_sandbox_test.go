package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome"
	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/stripe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingsync"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// sandboxEnv is what the provider sandbox test needs. It runs only when
// SHADWAYD_BILLING_SANDBOX=1, and refuses anything but Stripe test mode, so
// it can never charge a real card.
type sandboxEnv struct {
	dsn, stripeKey, metronomeToken, metronomeConfig string
}

func loadSandboxEnv(t *testing.T) sandboxEnv {
	t.Helper()
	if os.Getenv("SHADWAYD_BILLING_SANDBOX") != "1" {
		t.Skip("set SHADWAYD_BILLING_SANDBOX=1 to run against the Stripe and Metronome sandboxes")
	}
	env := sandboxEnv{
		dsn:             os.Getenv(dbtest.EnvDatabaseURL),
		stripeKey:       os.Getenv("STRIPE_SECRET_KEY"),
		metronomeToken:  os.Getenv("METRONOME_BEARER_TOKEN"),
		metronomeConfig: os.Getenv("SHADWAYD_METRONOME_CONFIG"),
	}
	if env.dsn == "" || env.metronomeToken == "" || env.metronomeConfig == "" {
		t.Fatal("the sandbox test needs a database, METRONOME_BEARER_TOKEN and SHADWAYD_METRONOME_CONFIG")
	}
	if !strings.HasPrefix(env.stripeKey, "sk_test_") && !strings.HasPrefix(env.stripeKey, "rk_test_") {
		t.Fatal("the sandbox test only runs with a Stripe test-mode key")
	}
	return env
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

// TestBillingSandboxLifecycle walks one organization through the real
// providers: Sandbox enrollment, a card, an upgrade, usage, a paid top-up, a
// declined top-up and a scheduled downgrade.
func TestBillingSandboxLifecycle(t *testing.T) {
	env := loadSandboxEnv(t)
	ctx := context.Background()
	store, err := storage.New(ctx, env.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	db, err := pgx.Connect(ctx, env.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })

	var mc struct {
		RateCardID      string                               `json:"rate_card_id"`
		CreditProductID string                               `json:"credit_product_id"`
		Plans           map[billing.Plan]metronome.PlanTerms `json:"plans"`
	}
	if err := json.Unmarshal([]byte(env.metronomeConfig), &mc); err != nil {
		t.Fatal(err)
	}
	ledger, err := metronome.New(metronome.Config{Token: env.metronomeToken, RateCardID: mc.RateCardID, CreditProductID: mc.CreditProductID, Plans: mc.Plans})
	if err != nil {
		t.Fatal(err)
	}
	payments, err := stripe.New(stripe.Config{
		SecretKey: env.stripeKey, SuccessURL: "https://example.com/billing?setup=complete",
		CancelURL: "https://example.com/billing?setup=canceled", ReturnURL: "https://example.com/billing",
	})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewBilling(store, ledger, payments, wallClock{})
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	syncer := billingsync.NewSyncer(store, ledger, payments, quiet)
	exporter := billingsync.NewExporter(store, ledger, quiet)

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Billing sandbox "+orgID, "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	actor := BillingActor{OrgID: orgID, UserID: ids.New("user"), Mode: "live", CanManage: true}
	t.Logf("organization %s", orgID)

	account := func() storage.BillingAccount {
		t.Helper()
		if err := store.RequestBillingSync(ctx, orgID); err != nil {
			t.Fatal(err)
		}
		if _, err := syncer.SyncOnce(ctx); err != nil {
			t.Fatalf("sync: %v", err)
		}
		a, err := store.GetBillingAccount(ctx, orgID)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	balanceAtLeast := func(cents float64) func() (bool, string) {
		return func() (bool, string) {
			a := account()
			got, _ := strconv.ParseFloat(a.BalanceCents, 64)
			return got >= cents, fmt.Sprintf("balance=%q sync_error=%q", a.BalanceCents, a.SyncError)
		}
	}

	// 1. Sandbox enrollment grants the $5 credit.
	change, err := svc.ChangePlan(ctx, actor, "sandbox-enroll-"+orgID, billing.PlanSandbox)
	if err != nil || change.Status != "completed" {
		t.Fatalf("enroll: %+v %v", change, err)
	}
	eventually(t, "sandbox credit", 3*time.Minute, balanceAtLeast(500))

	// 2. A payment session starts with Checkout, since no card is saved.
	session, err := svc.PaymentSession(ctx, actor)
	if err != nil || session.Kind != "setup" || !strings.HasPrefix(session.URL, "https://") {
		t.Fatalf("payment session: %+v %v", session, err)
	}

	// 3. A card attached outside Checkout is promoted to the invoice default.
	a, _ := store.GetBillingAccount(ctx, orgID)
	stripeCall(t, env.stripeKey, "/v1/payment_methods/pm_card_visa/attach", url.Values{"customer": {a.StripeCustomerID}})
	if got := account(); !got.PaymentMethod {
		t.Fatalf("saved card not detected: %+v", got)
	}

	// 4. Upgrading charges the subscription and grants the Developer credit.
	change, err = svc.ChangePlan(ctx, actor, "developer-"+orgID, billing.PlanDeveloper)
	if err != nil || change.Status != "completed" {
		t.Fatalf("upgrade: %+v %v", change, err)
	}
	eventually(t, "developer credit", 5*time.Minute, balanceAtLeast(2500))
	// Stripe holds a new invoice as a draft for about an hour before it
	// finalizes and charges it. Do that step now instead of waiting.
	var subscription sandboxInvoice
	eventually(t, "subscription invoice in Stripe", 5*time.Minute, func() (bool, string) {
		invoices := stripeInvoices(t, env.stripeKey, a.StripeCustomerID)
		for _, inv := range invoices {
			if inv.AmountDue > 0 && inv.Metadata[billing.TopUpMetadataKey] == "" {
				subscription = inv
				return true, ""
			}
		}
		return false, fmt.Sprintf("invoices=%+v", invoices)
	})
	if subscription.Status == "draft" {
		stripeCall(t, env.stripeKey, "/v1/invoices/"+subscription.ID+"/finalize", url.Values{})
	}
	if subscription.Status != "paid" {
		paid := stripeCall(t, env.stripeKey, "/v1/invoices/"+subscription.ID+"/pay", url.Values{})
		if paid["status"] != "paid" {
			t.Fatalf("subscription invoice not collected: %v", paid["status"])
		}
	}
	t.Logf("subscription invoice %s collected: %d cents", subscription.ID, subscription.AmountDue)

	// 5. Live usage reaches Metronome and is rated against the balance.
	before, _ := strconv.ParseFloat(account().BalanceCents, 64)
	usage := storage.UsageRecord{
		MeasurementID: "sandbox-email-" + orgID, OperationID: "sandbox-email-" + orgID, OrgID: orgID, Mode: "live",
		Capability: "email.send", ActionClass: "write", Meter: "email_sent_count", Unit: "count", Units: 10, At: time.Now().UTC(),
	}
	if err := store.RecordUsage(ctx, usage); err != nil {
		t.Fatal(err)
	}
	eventually(t, "usage exported", 2*time.Minute, func() (bool, string) {
		if _, err := exporter.ExportOnce(ctx); err != nil {
			return false, err.Error()
		}
		var state, lastError string
		if err := db.QueryRow(ctx, `select state, last_error from billing_outbox where usage_id = $1`, usage.MeasurementID).Scan(&state, &lastError); err != nil {
			return false, err.Error()
		}
		return state == storage.BillingExportDelivered, "outbox state=" + state + " " + lastError
	})
	eventually(t, "usage rated", 10*time.Minute, func() (bool, string) {
		a := account()
		got, _ := strconv.ParseFloat(a.BalanceCents, 64)
		return got <= before-20, fmt.Sprintf("balance=%v want <= %v", got, before-20)
	})

	// 6. A top-up is paid through Stripe and adds purchased credit.
	before, _ = strconv.ParseFloat(account().BalanceCents, 64)
	topUp, err := svc.TopUp(ctx, actor, "topup-"+orgID, 2500)
	if err != nil || topUp.Status != "pending" {
		t.Fatalf("top-up: %+v %v", topUp, err)
	}
	eventually(t, "top-up paid", 5*time.Minute, func() (bool, string) {
		account()
		got, err := svc.GetTopUp(ctx, actor, topUp.ID)
		return err == nil && got.Status == "paid", fmt.Sprintf("status=%q err=%v invoices=%+v", got.Status, err, stripeInvoices(t, env.stripeKey, a.StripeCustomerID))
	})
	eventually(t, "top-up credit", 5*time.Minute, balanceAtLeast(before+2500-1))

	// 7. A card that attaches but fails to charge declines the next top-up,
	// without blocking the account: its plan credit is still good.
	declining := stripeCall(t, env.stripeKey, "/v1/payment_methods/pm_card_chargeCustomerFail/attach", url.Values{"customer": {a.StripeCustomerID}})
	stripeCall(t, env.stripeKey, "/v1/customers/"+a.StripeCustomerID, url.Values{"invoice_settings[default_payment_method]": {declining["id"].(string)}})
	declined, err := svc.TopUp(ctx, actor, "topup-declined-"+orgID, 2500)
	if err != nil {
		t.Fatalf("declined top-up request: %v", err)
	}
	eventually(t, "top-up declined", 5*time.Minute, func() (bool, string) {
		account()
		got, err := svc.GetTopUp(ctx, actor, declined.ID)
		return err == nil && got.Status == "failed", fmt.Sprintf("status=%q err=%v invoices=%+v", got.Status, err, stripeInvoices(t, env.stripeKey, a.StripeCustomerID))
	})
	if got := account(); got.UsageBlocked {
		t.Fatalf("a declined top-up blocked the account: %+v", got)
	}

	// 8. Downgrading waits for the paid month to end.
	change, err = svc.ChangePlan(ctx, actor, "downgrade-"+orgID, billing.PlanSandbox)
	if err != nil || change.Status != "scheduled" || change.EffectiveAt == nil || !change.EffectiveAt.After(time.Now()) {
		t.Fatalf("downgrade: %+v %v", change, err)
	}
	t.Logf("downgrade scheduled for %s", change.EffectiveAt)
	if _, err := svc.ChangePlan(ctx, actor, "scale-"+orgID, billing.PlanScale); !errors.Is(err, ErrPlanChangeScheduled) {
		t.Fatalf("a change layered on a scheduled downgrade: %v", err)
	}

	// 9. The embeddable invoices view opens.
	if link, err := svc.DashboardURL(ctx, actor, billing.DashboardInvoices); err != nil || !strings.HasPrefix(link, "https://") {
		t.Fatalf("dashboard: %q %v", link, err)
	}
}

// TestBillingSandboxExhaustion proves the gate: spending past the Sandbox
// credit blocks the account, and a person's second Sandbox organization gets
// no credit at all.
func TestBillingSandboxExhaustion(t *testing.T) {
	env := loadSandboxEnv(t)
	ctx := context.Background()
	store, err := storage.New(ctx, env.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	var mc struct {
		RateCardID      string                               `json:"rate_card_id"`
		CreditProductID string                               `json:"credit_product_id"`
		Plans           map[billing.Plan]metronome.PlanTerms `json:"plans"`
	}
	if err := json.Unmarshal([]byte(env.metronomeConfig), &mc); err != nil {
		t.Fatal(err)
	}
	ledger, err := metronome.New(metronome.Config{Token: env.metronomeToken, RateCardID: mc.RateCardID, CreditProductID: mc.CreditProductID, Plans: mc.Plans})
	if err != nil {
		t.Fatal(err)
	}
	payments, err := stripe.New(stripe.Config{SecretKey: env.stripeKey, SuccessURL: "https://example.com/s", CancelURL: "https://example.com/c", ReturnURL: "https://example.com/r"})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewBilling(store, ledger, payments, wallClock{})
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	syncer := billingsync.NewSyncer(store, ledger, payments, quiet)
	exporter := billingsync.NewExporter(store, ledger, quiet)
	owner := ids.New("user")

	enroll := func() (BillingActor, func() storage.BillingAccount) {
		orgID := ids.New("org")
		if err := store.CreateOrganization(ctx, orgID, "Exhaustion "+orgID, "2026-08-12", []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		actor := BillingActor{OrgID: orgID, UserID: owner, Mode: "live", CanManage: true}
		if _, err := svc.ChangePlan(ctx, actor, "enroll-"+orgID, billing.PlanSandbox); err != nil {
			t.Fatal(err)
		}
		return actor, func() storage.BillingAccount {
			if err := store.RequestBillingSync(ctx, orgID); err != nil {
				t.Fatal(err)
			}
			if _, err := syncer.SyncOnce(ctx); err != nil {
				t.Fatal(err)
			}
			a, err := store.GetBillingAccount(ctx, orgID)
			if err != nil {
				t.Fatal(err)
			}
			return a
		}
	}

	first, firstAccount := enroll()
	eventually(t, "first organization funded", 3*time.Minute, func() (bool, string) {
		a := firstAccount()
		return a.BalanceCents == "500" && !a.UsageBlocked, fmt.Sprintf("%+v", a)
	})
	// 300 emails at $0.02 is $6, past the $5 credit.
	usage := storage.UsageRecord{
		MeasurementID: "exhaust-" + first.OrgID, OperationID: "exhaust-" + first.OrgID, OrgID: first.OrgID, Mode: "live",
		Capability: "email.send", ActionClass: "write", Meter: "email_sent_count", Unit: "count", Units: 300, At: time.Now().UTC(),
	}
	if err := store.RecordUsage(ctx, usage); err != nil {
		t.Fatal(err)
	}
	eventually(t, "exhausted account blocked", 10*time.Minute, func() (bool, string) {
		if _, err := exporter.ExportOnce(ctx); err != nil {
			return false, err.Error()
		}
		a := firstAccount()
		return a.UsageBlocked, fmt.Sprintf("balance=%q", a.BalanceCents)
	})
	if view, err := svc.Account(ctx, first); err != nil || view.Status != BillingExhausted {
		t.Fatalf("account view=%+v err=%v", view, err)
	}

	_, secondAccount := enroll()
	eventually(t, "second organization has no credit", 3*time.Minute, func() (bool, string) {
		a := secondAccount()
		return a.SyncedAt != nil && a.UsageBlocked, fmt.Sprintf("%+v", a)
	})
}

func eventually(t *testing.T, what string, timeout time.Duration, check func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		ok, detail := check()
		if ok {
			t.Logf("%s: ok", what)
			return
		}
		last = detail
		time.Sleep(5 * time.Second)
	}
	t.Fatalf("%s: not reached after %s: %s", what, timeout, last)
}

func stripeCall(t *testing.T, key, path string, form url.Values) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://api.stripe.com"+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(key, "")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("stripe %s: status %d: %v", path, resp.StatusCode, out)
	}
	return out
}

type sandboxInvoice struct {
	ID         string            `json:"id"`
	Status     string            `json:"status"`
	AmountPaid int64             `json:"amount_paid"`
	AmountDue  int64             `json:"amount_due"`
	Attempts   int64             `json:"attempt_count"`
	Metadata   map[string]string `json:"metadata"`
}

func stripeInvoices(t *testing.T, key, customer string) []sandboxInvoice {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://api.stripe.com/v1/invoices?limit=20&customer="+url.QueryEscape(customer), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(key, "")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Data []sandboxInvoice `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Data
}
