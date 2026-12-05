package storage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

func TestListPlanlessOrganizations(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	ownerless, _, _, _ := seedAgentFor(t, s)
	identity := sessionauth.Identity{UserID: ids.New("user"), OrganizationID: ids.New("clerkorg"), OrganizationName: "Test", OrganizationRole: "org:admin"}
	owned, err := s.Admit(ctx, identity, "", "", nil, "open", "2026-08-12", AdmissionGrants{})
	if err != nil {
		t.Fatal(err)
	}
	planless := func() map[string]string {
		t.Helper()
		orgs, err := s.ListPlanlessOrganizations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string]string, len(orgs))
		for _, org := range orgs {
			out[org.OrgID] = org.OwnerUserID
		}
		return out
	}
	before := planless()
	if owner, ok := before[ownerless]; !ok || owner != "" {
		t.Fatalf("ownerless org: %q %v", owner, ok)
	}
	if owner := before[owned.OrgID]; owner != identity.UserID {
		t.Fatalf("owner=%q want %q", owner, identity.UserID)
	}
	if _, err := s.ActivateSandboxPlan(ctx, owned.OrgID, identity.UserID); err != nil {
		t.Fatal(err)
	}
	if _, ok := planless()[owned.OrgID]; ok {
		t.Fatal("activated org still listed")
	}
}

func TestPlanCreationCapsAreAtomicAcrossModes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, actor, agent, revision := seedAgentFor(t, s)
	if err := s.PublishStandardPlan(ctx, org, ids.New("plan"), billingplan.Sandbox, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().UTC().Add(47 * time.Hour)
	newMandate := func(mode string) NewMandate {
		id := ids.New("mnd")
		return NewMandate{MandateID: id, OrgID: org, Mode: mode, AgentID: agent, AgentRevisionID: revision, Objective: "bounded evaluation", CreatedBy: actor, ExpiresAt: &expires, Authority: []byte(`{}`), SignedDocument: []byte(`{}`), Created: outbox.Event{OrgID: org, Mode: mode, MandateID: id, Type: outbox.TypeMandateCreated, Data: []byte(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: id}}
	}
	const requests = 20
	results := make([]error, requests)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			mode := "test"
			if i%2 == 0 {
				mode = "live"
			}
			results[i] = s.CreateMandate(ctx, newMandate(mode))
		}()
	}
	close(start)
	wg.Wait()
	successes := 0
	for _, err := range results {
		if err == nil {
			successes++
			continue
		}
		var limit *PlanLimitError
		if !errors.As(err, &limit) || limit.Reason != "open_mandates" {
			t.Fatalf("unexpected denial: %v", err)
		}
	}
	if successes != 5 {
		t.Fatalf("admitted %d mandates, want 5", successes)
	}
	if _, err := s.pool.Exec(ctx, `update mandates set status='completed' where org_id=$1`, org); err != nil {
		t.Fatal(err)
	}
	for range 15 {
		n := newMandate("test")
		if err := s.CreateMandate(ctx, n); err != nil {
			t.Fatal(err)
		}
		if _, err := s.pool.Exec(ctx, `update mandates set status='completed' where id=$1`, n.MandateID); err != nil {
			t.Fatal(err)
		}
	}
	var limit *PlanLimitError
	if err := s.CreateMandate(ctx, newMandate("test")); !errors.As(err, &limit) || limit.Reason != "mandate_creations_per_day" || limit.RetryAt.Hour() != 0 || limit.RetryAt.Location() != time.UTC {
		t.Fatalf("daily limit = %+v, error %v", limit, err)
	}
}

func TestSandboxLifetimeAndPlanHistory(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	version := ids.New("plan")
	if err := s.PublishStandardPlan(ctx, org, version, billingplan.Sandbox, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateMandate(ctx, NewMandate{OrgID: org}); err == nil {
		t.Fatal("unbounded sandbox mandate accepted")
	} else {
		var limit *PlanLimitError
		if !errors.As(err, &limit) || limit.Reason != "mandate_lifetime" {
			t.Fatalf("error = %v", err)
		}
	}
	if _, err := s.pool.Exec(ctx, `update plan_entitlements set plan='scale' where version=$1`, version); err == nil {
		t.Fatal("plan history overwritten")
	}
	if err := s.PublishStandardPlan(ctx, org, ids.New("plan"), billingplan.Scale, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	plan, err := s.GetPlanEntitlement(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Plan != billingplan.Sandbox {
		t.Fatal("future plan activated early")
	}
}

func TestPlanAndCreationTimeAdvanceWhileTransactionWaits(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, actor, agent, revision := seedAgentFor(t, s)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var began time.Time
	if err := tx.QueryRow(ctx, `select now()`).Scan(&began); err != nil {
		t.Fatal(err)
	}
	effective := began.Add(50 * time.Millisecond)
	version := ids.New("plan")
	if err := s.PublishStandardPlan(ctx, org, version, billingplan.Sandbox, effective); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `select pg_sleep(0.1)`); err != nil {
		t.Fatal(err)
	}
	q := sqlcgen.New(tx)
	if err := q.LockPlanOrganization(ctx, org); err != nil {
		t.Fatal(err)
	}
	plan, err := q.GetEffectivePlan(ctx, org)
	if err != nil || plan.Version != version {
		t.Fatalf("newly effective plan missed: %+v, %v", plan, err)
	}
	usage, err := q.GetPlanCreationUsage(ctx, org)
	if err != nil || !usage.CheckedAt.After(effective) {
		t.Fatalf("creation check used transaction time: %+v, %v", usage, err)
	}
	id := ids.New("mnd")
	expires := effective.Add(time.Hour)
	if err := q.InsertMandate(ctx, sqlcgen.InsertMandateParams{ID: id, OrgID: org, Mode: "test", AgentID: agent, AgentRevisionID: revision, CapabilityRevisionIds: []string{}, Guidance: []string{}, Objective: "timing", CreatedBy: actor, ExpiresAt: &expires, Metadata: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	var created time.Time
	if err := tx.QueryRow(ctx, `select created_at from mandates where id=$1`, id).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if created.Before(usage.CheckedAt) {
		t.Fatalf("new mandate backdated before admission: %v < %v", created, usage.CheckedAt)
	}
}
