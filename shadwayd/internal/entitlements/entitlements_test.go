package entitlements_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// fakeProvisioner counts calls and succeeds; enough to observe that
// entitlement transitions drive the backing resources.
type fakeProvisioner struct {
	mu         sync.Mutex
	provisions int
	suspends   int
	repairs    int
}

func (f *fakeProvisioner) Provision(_ context.Context, req provisioning.ProvisionRequest) (provisioning.Resource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.provisions++
	return provisioning.Resource{
		ExternalRef: fmt.Sprintf("ext-%s-%d", req.ResourceID, f.provisions),
		Credentials: []byte("cred"),
	}, nil
}

func (f *fakeProvisioner) Suspend(context.Context, provisioning.Handle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspends++
	return nil
}

func (f *fakeProvisioner) Repair(context.Context, provisioning.Handle) (provisioning.Resource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repairs++
	return provisioning.Resource{}, nil
}

func (f *fakeProvisioner) Release(context.Context, provisioning.Handle) error { return nil }

func (f *fakeProvisioner) counts() (provisions, suspends, repairs int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.provisions, f.suspends, f.repairs
}

// fixture wires the entitlements service over a real store, with the fake
// provisioner backing the email add-on's inbox and nothing else — so the other
// add-ons exercise the no-provisioner path exactly as the current binary does.
type fixture struct {
	store *storage.Store
	pool  *pgxpool.Pool
	svc   *entitlements.Service
	fake  *fakeProvisioner
	orgID string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open seed pool: %v", err)
	}
	t.Cleanup(pool.Close)

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Entitlements Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}

	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x22}, 32))
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeProvisioner{}
	registry := provisioning.NewRegistry()
	registry.Register("email_sender", "fakemail", fake)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	resources := provisioning.NewService(provisioning.Deps{
		Store: store, Cipher: cipher, Registry: registry, Clock: realClock{}, Logger: logger,
	})
	svc := entitlements.NewService(entitlements.Deps{
		Store: store, Resources: resources, Clock: realClock{}, Logger: logger,
	})
	return &fixture{store: store, pool: pool, svc: svc, fake: fake, orgID: orgID}
}

// seedUsage inserts a minimal mandate graph and one usage row against it.
func (f *fixture) seedUsage(t *testing.T, capability string, units int64, at time.Time) {
	t.Helper()
	ctx := context.Background()
	actorID, agentID, agentRevID, mandateID := ids.New("act"), ids.New("agt"), ids.New("agr"), ids.New("mnd")
	seeds := []struct {
		sql  string
		args []any
	}{
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','T')`,
			[]any{actorID, f.orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`,
			[]any{agentID, f.orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`,
			[]any{agentRevID, agentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1,$2,'test',$3,$4,'meter','working',$5)`,
			[]any{mandateID, f.orgID, agentID, agentRevID, actorID}},
	}
	for _, s := range seeds {
		if _, err := f.pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed usage graph: %v", err)
		}
	}
	if err := f.store.RecordUsage(ctx, storage.UsageRecord{
		OperationID: ids.New("op"), OrgID: f.orgID, Mode: "test", MandateID: mandateID,
		Capability: capability, ActionClass: "write", Units: units, At: at,
	}); err != nil {
		t.Fatal(err)
	}
}

func checkCode(t *testing.T, err error, wantCode string, wantRetryable bool) {
	t.Helper()
	var ce *entitlements.CheckError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *CheckError %s", err, wantCode)
	}
	if ce.Code != wantCode || ce.Retryable != wantRetryable {
		t.Fatalf("check = %s retryable=%v, want %s retryable=%v", ce.Code, ce.Retryable, wantCode, wantRetryable)
	}
}

// TestGrantProvisionsBackingResources: activating the email add-on provisions
// its inbox; a re-grant finds the same resource instead of a second one.
func TestGrantProvisionsBackingResources(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	ent, outcomes, err := f.svc.Grant(ctx, f.orgID, "test", "email", "beta-standard", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ent.Status != storage.EntitlementActive {
		t.Fatalf("entitlement = %q, want active", ent.Status)
	}
	if len(outcomes) != 1 || outcomes[0].Status != storage.ResourceActive || outcomes[0].Err != "" {
		t.Fatalf("outcomes = %+v, want one active email_sender", outcomes)
	}

	_, again, err := f.svc.Grant(ctx, f.orgID, "test", "email", "beta-standard", nil)
	if err != nil {
		t.Fatal(err)
	}
	if again[0].ResourceID != outcomes[0].ResourceID {
		t.Fatal("re-grant provisioned a second inbox")
	}
	if p, _, _ := f.fake.counts(); p != 1 {
		t.Fatalf("provider provision calls = %d, want 1", p)
	}
}

// TestGrantWithoutProvisionerStillGrants: the entitlement is billing state; a
// missing provider binding is reported per resource, not a reason to refuse
// the grant. Execution stays safe regardless — nothing can run against an
// unprovisioned resource.
func TestGrantWithoutProvisionerStillGrants(t *testing.T) {
	f := newFixture(t)
	ent, outcomes, err := f.svc.Grant(context.Background(), f.orgID, "test", "sms", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ent.Status != storage.EntitlementActive {
		t.Fatalf("entitlement = %q, want active", ent.Status)
	}
	if len(outcomes) != 1 || !strings.Contains(outcomes[0].Err, "no provisioner registered") {
		t.Fatalf("outcomes = %+v, want a no-provisioner report for sms_sender", outcomes)
	}
	if err := f.svc.Check(context.Background(), f.orgID, "test", "sms.send"); err != nil {
		t.Fatalf("check after grant = %v, want allowed (resource readiness is not the entitlement's gate)", err)
	}
}

// TestCheckLifecycle walks the gate through the states: never granted, active,
// suspended (retryable), resumed, ended, and an unknown capability family.
func TestCheckLifecycle(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	checkCode(t, f.svc.Check(ctx, f.orgID, "test", "email.send"), entitlements.CodeNotEnabled, false)
	checkCode(t, f.svc.Check(ctx, f.orgID, "test", "carrier_pigeon.dispatch"), entitlements.CodeNotEnabled, false)

	if _, _, err := f.svc.Grant(ctx, f.orgID, "test", "email", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Check(ctx, f.orgID, "test", "email.send"); err != nil {
		t.Fatalf("active check = %v, want allowed", err)
	}
	// The grant is mode-scoped: live holds nothing.
	checkCode(t, f.svc.Check(ctx, f.orgID, "live", "email.send"), entitlements.CodeNotEnabled, false)

	if _, _, err := f.svc.Suspend(ctx, f.orgID, "test", "email"); err != nil {
		t.Fatal(err)
	}
	checkCode(t, f.svc.Check(ctx, f.orgID, "test", "email.send"), entitlements.CodeUnavailable, true)

	if _, _, err := f.svc.Resume(ctx, f.orgID, "test", "email"); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Check(ctx, f.orgID, "test", "email.send"); err != nil {
		t.Fatalf("resumed check = %v, want allowed", err)
	}

	if _, _, err := f.svc.End(ctx, f.orgID, "test", "email"); err != nil {
		t.Fatal(err)
	}
	checkCode(t, f.svc.Check(ctx, f.orgID, "test", "email.send"), entitlements.CodeNotEnabled, false)
}

// TestCheckEnforcesMonthlyQuota: usage inside the current month counts against
// the quota; usage from an earlier month does not.
func TestCheckEnforcesMonthlyQuota(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	quota := int64(5)
	if _, _, err := f.svc.Grant(ctx, f.orgID, "test", "email", "", &quota); err != nil {
		t.Fatal(err)
	}

	// Old usage is outside the window; current usage below quota still passes.
	f.seedUsage(t, "email.send", 100, time.Now().UTC().AddDate(0, -2, 0))
	f.seedUsage(t, "email.send", 4, time.Now().UTC())
	if err := f.svc.Check(ctx, f.orgID, "test", "email.send"); err != nil {
		t.Fatalf("under-quota check = %v, want allowed", err)
	}

	f.seedUsage(t, "email.wait", 1, time.Now().UTC())
	checkCode(t, f.svc.Check(ctx, f.orgID, "test", "email.send"), entitlements.CodeQuotaExceeded, false)

	// Another add-on's usage never counts against this one.
	if _, _, err := f.svc.Grant(ctx, f.orgID, "test", "browser", "", &quota); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Check(ctx, f.orgID, "test", "browser.run"); err != nil {
		t.Fatalf("browser check = %v, want allowed (email usage must not count)", err)
	}
}

// TestSuspendAndResumeDriveBackingResources: ending or suspending an add-on
// suspends its provisioned resources; resuming repairs them back to active.
func TestSuspendAndResumeDriveBackingResources(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, outcomes, err := f.svc.Grant(ctx, f.orgID, "test", "email", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resourceID := outcomes[0].ResourceID

	if _, outcomes, err = f.svc.End(ctx, f.orgID, "test", "email"); err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 1 || outcomes[0].Status != storage.ResourceSuspended {
		t.Fatalf("end outcomes = %+v, want the inbox suspended (not released)", outcomes)
	}
	row, err := f.store.GetManagedResource(ctx, resourceID, f.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != storage.ResourceSuspended || len(row.CredentialsCiphertext) == 0 {
		t.Fatalf("resource = %q, want suspended with credentials kept for a possible re-grant", row.Status)
	}

	if _, outcomes, err = f.svc.Grant(ctx, f.orgID, "test", "email", "", nil); err != nil {
		t.Fatal(err)
	}
	if outcomes[0].ResourceID != resourceID || outcomes[0].Status != storage.ResourceActive {
		t.Fatalf("re-grant outcomes = %+v, want the same inbox repaired to active", outcomes)
	}
	if _, s, r := f.fake.counts(); s != 1 || r != 1 {
		t.Fatalf("provider calls = %d suspends %d repairs, want 1 and 1", s, r)
	}
}

// TestReconcileReportsUsageAndCosts: the operator report pairs each
// entitlement with its windowed usage and aggregates provider charges.
func TestReconcileReportsUsageAndCosts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	quota := int64(50)
	_, outcomes, err := f.svc.Grant(ctx, f.orgID, "test", "email", "beta-standard", &quota)
	if err != nil {
		t.Fatal(err)
	}
	f.seedUsage(t, "email.send", 7, time.Now().UTC())
	if err := f.store.RecordProviderCost(ctx, storage.ProviderCost{
		OperationID: "monthly:" + outcomes[0].ResourceID, OrgID: f.orgID, Mode: "test",
		ResourceID: outcomes[0].ResourceID, Provider: "fakemail", Kind: "monthly",
		AmountMicros: 2_000_000, Currency: "USD", OccurredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	report, err := f.svc.Reconcile(ctx, f.orgID, "test", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Entitlements) != 1 || report.Entitlements[0].UsedUnits != 7 {
		t.Fatalf("report entitlements = %+v, want email with 7 used units", report.Entitlements)
	}
	if len(report.Costs) != 1 || report.Costs[0].AmountMicros != 2_000_000 ||
		report.Costs[0].ResourceType != "email_sender" {
		t.Fatalf("report costs = %+v, want one 2000000-micro email_sender line", report.Costs)
	}
}

// TestGrantPlanGrantsEveryAddon: the beta bundle grants all six families in
// one operation, reporting per-resource outcomes for each.
func TestGrantPlanGrantsEveryAddon(t *testing.T) {
	f := newFixture(t)
	ents, _, err := f.svc.GrantPlan(context.Background(), f.orgID, "test", "beta-standard", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 6 {
		t.Fatalf("granted %d entitlements, want 6", len(ents))
	}
	for _, capability := range []string{"email.send", "mailbox.read_thread", "phone.call", "sms.send", "browser.run", "research.search"} {
		if err := f.svc.Check(context.Background(), f.orgID, "test", capability); err != nil {
			t.Fatalf("check %s after plan grant = %v, want allowed", capability, err)
		}
	}
}

// TestGrantMailboxDoesNotAutoProvision proves the deliberate asymmetry: granting
// the mailbox add-on enables it but provisions nothing, because a mailbox needs
// an operator to supply {toolkit, user} before a connection can begin.
func TestGrantMailboxDoesNotAutoProvision(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	ent, outcomes, err := f.svc.Grant(ctx, f.orgID, "test", "mailbox", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ent.Status != storage.EntitlementActive {
		t.Fatalf("entitlement = %q, want active", ent.Status)
	}
	if len(outcomes) != 0 {
		t.Fatalf("mailbox grant outcomes = %+v, want none (not auto-provisioned)", outcomes)
	}
	// The gate still allows the family — readiness is not the entitlement's gate.
	if err := f.svc.Check(ctx, f.orgID, "test", "mailbox.read_thread"); err != nil {
		t.Fatalf("check after mailbox grant = %v, want allowed", err)
	}
	// No email_inbox resource was created.
	rows, err := f.store.ListManagedResources(ctx, f.orgID, "test",
		storage.ManagedResourceFilter{ResourceTypes: []string{"email_inbox"}}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("mailbox grant created %d email_inbox rows, want 0", len(rows))
	}
}

// TestAdmit exercises the admission predicate the executor runs inside the
// effect-intent transaction. It mirrors Check, plus the concurrency reservation:
// outstanding intents count against quota alongside recorded usage.
func TestAdmit(t *testing.T) {
	quota := func(n int64) *int64 { return &n }
	cases := []struct {
		name      string
		snap      storage.EntitlementSnapshot
		wantAdmit bool
		wantCode  string
	}{
		{"absent", storage.EntitlementSnapshot{Found: false}, false, entitlements.CodeNotEnabled},
		{"suspended", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementSuspended}, false, entitlements.CodeUnavailable},
		{"ended", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementEnded}, false, entitlements.CodeNotEnabled},
		{"active unmetered", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementActive}, true, ""},
		{"under quota", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementActive, QuotaUnits: quota(2), Used: 1}, true, ""},
		{"quota met by usage", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementActive, QuotaUnits: quota(1), Used: 1}, false, entitlements.CodeQuotaExceeded},
		{"quota met by reservation", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementActive, QuotaUnits: quota(1), Used: 0, Outstanding: 1}, false, entitlements.CodeQuotaExceeded},
		{"sandbox quota unavailable", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementActive, PlanQuotaUnavailable: true}, false, entitlements.CodeUnavailable},
		{"sandbox quota met by usage", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementActive, PlanQuotaLimit: quota(10), PlanQuotaUsed: 10}, false, entitlements.CodeQuotaExceeded},
		{"sandbox quota met by pending requests", storage.EntitlementSnapshot{Found: true, Status: storage.EntitlementActive, PlanQuotaLimit: quota(10), PlanQuotaUsed: 8, PlanQuotaOutstanding: 2}, false, entitlements.CodeQuotaExceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := entitlements.Admit(tc.snap)
			if got.Admit != tc.wantAdmit || got.ErrorCode != tc.wantCode {
				t.Errorf("Admit(%+v) = %+v, want admit=%v code=%q", tc.snap, got, tc.wantAdmit, tc.wantCode)
			}
		})
	}
}
