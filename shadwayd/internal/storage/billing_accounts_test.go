package storage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// enrolledAccount creates a mapped, enrolled billing account for org.
func enrolledAccount(t *testing.T, s *Store, org string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.EnsureBillingAccount(ctx, org); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBillingStripeCustomer(ctx, org, ids.New("cus")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBillingMetronomeCustomer(ctx, org, ids.New("met")); err != nil {
		t.Fatal(err)
	}
	if err := s.BindBillingContract(ctx, org, ids.New("contract"), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
}

func claimOrg(t *testing.T, s *Store, org string) bool {
	t.Helper()
	targets, err := s.ClaimBillingSyncs(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		if target.OrgID == org {
			return true
		}
	}
	return false
}

func TestBillingAccountSyncGatesUsage(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)

	if blocked, err := s.q.GetBillingUsageBlocked(ctx, org); err != nil || blocked {
		t.Fatalf("an organization without billing must never be blocked: %v %v", blocked, err)
	}
	enrolledAccount(t, s, org)
	account, err := s.GetBillingAccount(ctx, org)
	if err != nil || !account.Enrolled() || account.UsageBlocked || account.BalanceCents != "" {
		t.Fatalf("new account=%+v err=%v", account, err)
	}

	if !claimOrg(t, s, org) {
		t.Fatal("a newly enrolled account was not due for sync")
	}
	if claimOrg(t, s, org) {
		t.Fatal("a leased account was claimed twice")
	}
	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "0", PaymentMethod: true}); err != nil {
		t.Fatal(err)
	}
	account, err = s.GetBillingAccount(ctx, org)
	if err != nil || !account.UsageBlocked || account.BalanceCents != "0" || account.SyncedAt == nil {
		t.Fatalf("exhausted account=%+v err=%v", account, err)
	}

	stripeID := account.StripeCustomerID
	found, ok, err := s.RequestBillingSyncForCustomer(ctx, "stripe", stripeID)
	if err != nil || !ok || found != org {
		t.Fatalf("webhook lookup=%q %v %v", found, ok, err)
	}
	if _, ok, err := s.RequestBillingSyncForCustomer(ctx, "stripe", "cus_unknown"); err != nil || ok {
		t.Fatalf("unknown customer ok=%v err=%v", ok, err)
	}
	if !claimOrg(t, s, org) {
		t.Fatal("a webhook-requested sync was not claimed")
	}
	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "2500", PaymentMethod: true, Delinquent: true}); err != nil {
		t.Fatal(err)
	}
	if account, _ = s.GetBillingAccount(ctx, org); !account.UsageBlocked {
		t.Fatal("a delinquent account must stay blocked even with credit")
	}
	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "2500", PaymentMethod: true}); err != nil {
		t.Fatal(err)
	}
	if account, _ = s.GetBillingAccount(ctx, org); account.UsageBlocked {
		t.Fatal("a funded, paid-up account is still blocked")
	}

	if err := s.RequestBillingSync(ctx, org); err != nil {
		t.Fatal(err)
	}
	if !claimOrg(t, s, org) {
		t.Fatal("requested sync not claimed")
	}
	if err := s.RecordBillingSyncFailure(ctx, org, "metronome_unavailable"); err != nil {
		t.Fatal(err)
	}
	if account, _ = s.GetBillingAccount(ctx, org); account.BalanceCents != "2500" || account.SyncError != "metronome_unavailable" {
		t.Fatalf("failed sync overwrote the last snapshot: %+v", account)
	}
}

func TestBlockedAccountPausesTasksAndRefusesLiveMandates(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, actor, agent, revision := seedAgentFor(t, s)
	enrolledAccount(t, s, org)
	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "-3"}); err != nil {
		t.Fatal(err)
	}
	newMandate := func(mode string) NewMandate {
		id := ids.New("mnd")
		return NewMandate{MandateID: id, OrgID: org, Mode: mode, AgentID: agent, AgentRevisionID: revision, Objective: "work", CreatedBy: actor, Authority: []byte(`{}`), SignedDocument: []byte(`{}`), Created: outbox.Event{OrgID: org, Mode: mode, MandateID: id, Type: outbox.TypeMandateCreated, Data: []byte(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: id}}
	}
	var limit *PlanLimitError
	if err := s.CreateMandate(ctx, newMandate("live")); !errors.As(err, &limit) || limit.Reason != "billing_blocked" {
		t.Fatalf("live mandate on exhausted balance: %v", err)
	}
	test := newMandate("test")
	if err := s.CreateMandate(ctx, test); err != nil {
		t.Fatalf("test mode must not be gated: %v", err)
	}

	live := newMandate("live")
	if _, err := s.pool.Exec(ctx, `update billing_accounts set balance_cents = 100 where org_id = $1`, org); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateMandate(ctx, live); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := s.pool.QueryRow(ctx, `select task_id from tasks where mandate_id = $1`, live.MandateID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if control, err := s.GetTaskControl(ctx, taskID); err != nil || control.BillingBlocked {
		t.Fatalf("funded control=%+v err=%v", control, err)
	}
	if _, err := s.pool.Exec(ctx, `update billing_accounts set balance_cents = 0 where org_id = $1`, org); err != nil {
		t.Fatal(err)
	}
	if control, err := s.GetTaskControl(ctx, taskID); err != nil || !control.BillingBlocked {
		t.Fatalf("exhausted control=%+v err=%v", control, err)
	}
}

func TestBillingCommandsSerializePerOrganization(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	request := json.RawMessage(`{"plan":"developer"}`)

	first, fresh, err := s.ClaimBillingCommand(ctx, org, "plan_change", "key-1", request, time.Minute)
	if err != nil || !fresh || first.State != BillingCommandPending {
		t.Fatalf("first=%+v fresh=%v err=%v", first, fresh, err)
	}
	replay, fresh, err := s.ClaimBillingCommand(ctx, org, "plan_change", "key-1", json.RawMessage(`{ "plan" : "developer" }`), time.Minute)
	if err != nil || fresh || replay.ID != first.ID {
		t.Fatalf("replay=%+v fresh=%v err=%v", replay, fresh, err)
	}
	if _, _, err := s.ClaimBillingCommand(ctx, org, "plan_change", "key-1", json.RawMessage(`{"plan":"scale"}`), time.Minute); !errors.Is(err, ErrBillingCommandConflict) {
		t.Fatalf("changed request err=%v", err)
	}
	if _, _, err := s.ClaimBillingCommand(ctx, org, "plan_change", "key-2", request, time.Minute); !errors.Is(err, ErrBillingBusy) {
		t.Fatalf("concurrent change err=%v", err)
	}
	if _, _, err := s.ClaimBillingCommand(ctx, org, "topup", "key-2", json.RawMessage(`{"amount_cents":2500}`), time.Minute); err != nil {
		t.Fatalf("a different kind must not be blocked: %v", err)
	}

	if err := s.UpdateBillingCommand(ctx, first.ID, BillingCommandSucceeded, json.RawMessage(`{"status":"completed"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateBillingCommand(ctx, first.ID, BillingCommandFailed, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetBillingCommand(ctx, org, "plan_change", first.ID)
	if err != nil || got.State != BillingCommandSucceeded {
		t.Fatalf("a succeeded command changed: %+v err=%v", got, err)
	}
	if _, _, err := s.ClaimBillingCommand(ctx, org, "plan_change", "key-3", request, time.Minute); err != nil {
		t.Fatalf("a finished change still blocks new ones: %v", err)
	}
	if _, err := s.GetBillingCommand(ctx, seedOrg(t, s), "plan_change", first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("command visible across tenants: %v", err)
	}
}

func TestPublishPlanIsIdempotentAndAnchorsSandboxOwner(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	owner := ids.New("user")
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)

	for range 2 {
		if err := s.PublishPlan(ctx, org, "plan_v1_"+org, billingplan.Sandbox, now, owner); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := s.GetPlanEntitlement(ctx, org)
	if err != nil || plan.Plan != billingplan.Sandbox || plan.SandboxActivatedAt == nil {
		t.Fatalf("sandbox plan=%+v err=%v", plan, err)
	}

	future := now.Add(30 * 24 * time.Hour)
	if err := s.PublishPlan(ctx, org, "plan_v2_"+org, billingplan.Developer, future, owner); err != nil {
		t.Fatal(err)
	}
	if plan, _ := s.GetPlanEntitlement(ctx, org); plan.Plan != billingplan.Sandbox {
		t.Fatal("a future plan took effect early")
	}
	scheduled, err := s.GetScheduledPlan(ctx, org)
	if err != nil || scheduled.Plan != billingplan.Developer || !scheduled.EffectiveAt.Equal(future) {
		t.Fatalf("scheduled=%+v err=%v", scheduled, err)
	}
	if err := s.PublishPlan(ctx, seedOrg(t, s), ids.New("plan"), billingplan.Sandbox, now, ""); err == nil {
		t.Fatal("Sandbox without a verified owner was published")
	}
}

func TestBillingExportLeaseCarriesEnrollment(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	enrolledAccount(t, s, org)
	usage := UsageRecord{MeasurementID: mandate + ":email", OperationID: mandate + ":op", OrgID: org, MandateID: mandate, Mode: "live", Meter: "email_sent_count", Unit: "count", Units: 1, At: time.Now().UTC()}
	if err := s.RecordUsage(ctx, usage); err != nil {
		t.Fatal(err)
	}

	for {
		batch, err := s.LeaseBillingExports(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch.Items) == 0 {
			t.Fatal("recorded live usage was never leased")
		}
		for _, item := range batch.Items {
			if item.UsageID != usage.MeasurementID {
				continue
			}
			if item.CustomerID == "" || item.ContractID == "" || item.UsageStartedAt == nil || item.Meter != "email_sent_count" {
				t.Fatalf("export item=%+v", item)
			}
			if err := s.SettleBillingExports(ctx, batch.LeaseToken, BillingExportDelivered, "", []string{item.UsageID}); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkBillingUsageExported(ctx, []string{org}); err != nil {
				t.Fatal(err)
			}
			return
		}
		// Other suites' rows share this database; settle them and keep looking.
		others := make([]string, 0, len(batch.Items))
		for _, item := range batch.Items {
			others = append(others, item.UsageID)
		}
		if err := s.SettleBillingExports(ctx, batch.LeaseToken, BillingExportSkipped, "test", others); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOrganizationLevelUsageAndConflicts(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	at := time.Now().UTC().Truncate(time.Microsecond)
	rental := UsageRecord{MeasurementID: "number:" + org + ":0", OperationID: ids.New("mr"), OrgID: org, Mode: "live", Capability: "phone.number", ActionClass: "rental", Meter: "additional_us_number_periods", Unit: "month", Units: 1, At: at}
	for range 2 {
		if err := s.RecordUsage(ctx, rental); err != nil {
			t.Fatalf("usage without a mandate: %v", err)
		}
	}
	changed := rental
	changed.Units = 2
	if err := s.RecordUsage(ctx, changed); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("changed replay err=%v", err)
	}
	var exported int
	if err := s.pool.QueryRow(ctx, `select count(*) from billing_outbox where usage_id = $1`, rental.MeasurementID).Scan(&exported); err != nil || exported != 1 {
		t.Fatalf("outbox rows=%d err=%v", exported, err)
	}
}

func TestSandboxCreditGoesToTheFirstOrganizationOnly(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := ids.New("user")
	first, second := seedOrg(t, s), seedOrg(t, s)
	for range 2 {
		if ok, err := s.SandboxCreditEligible(ctx, first, owner); err != nil || !ok {
			t.Fatalf("first organization eligible=%v err=%v", ok, err)
		}
	}
	if ok, err := s.SandboxCreditEligible(ctx, second, owner); err != nil || ok {
		t.Fatalf("second organization eligible=%v err=%v", ok, err)
	}
	if err := s.PublishPlan(ctx, second, ids.New("plan"), billingplan.Sandbox, time.Now().Add(-time.Minute), owner); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.SandboxCreditEligible(ctx, first, owner); !ok {
		t.Fatal("publishing a second Sandbox plan moved the credit")
	}
}

func TestDisputeHoldBlocksUsage(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	enrolledAccount(t, s, org)
	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "5000"}); err != nil {
		t.Fatal(err)
	}
	account, _ := s.GetBillingAccount(ctx, org)
	if _, ok, err := s.SetBillingPaymentHold(ctx, account.StripeCustomerID, true); err != nil || !ok {
		t.Fatalf("hold ok=%v err=%v", ok, err)
	}
	if account, _ = s.GetBillingAccount(ctx, org); !account.UsageBlocked || !account.PaymentHold {
		t.Fatalf("held account=%+v", account)
	}
	if _, _, err := s.SetBillingPaymentHold(ctx, account.StripeCustomerID, false); err != nil {
		t.Fatal(err)
	}
	if account, _ = s.GetBillingAccount(ctx, org); account.UsageBlocked {
		t.Fatal("a released hold still blocks")
	}
}
