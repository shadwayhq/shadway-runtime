package storage

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// routedFixture is a live-mode workspace with people, a Finance role and a
// live mandate, so routed approvals mail the way production does.
type routedFixture struct {
	store     *Store
	orgID     string
	mandateID string
	finance   string
	// ada and eve are in Finance; eve turned approval emails off. carol is
	// the backup. dave belongs to the workspace and to no route.
	ada, eve, carol, dave string
}

func newRoutedFixture(t *testing.T) routedFixture {
	t.Helper()
	s := testStore(t)
	ctx := context.Background()
	orgID, actorID, agentID, agentRevisionID := seedAgentFor(t, s)
	f := routedFixture{store: s, orgID: orgID}
	f.ada, f.eve, f.carol, f.dave = seedPerson(t, s, orgID), seedPerson(t, s, orgID), seedPerson(t, s, orgID), seedPerson(t, s, orgID)
	if _, err := s.PutNotificationPreferences(ctx, orgID, f.eve, NotificationPreferences{Approvals: "off", TaskFinished: "off", TaskFailed: "off"}); err != nil {
		t.Fatal(err)
	}
	role, err := s.CreateWorkspaceRole(ctx, NewWorkspaceRole{
		ID: ids.New("wrl"), OrgID: orgID, Mode: "live", Name: "Finance", CreatedBy: actorID, Members: []string{f.ada, f.eve},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.finance = role.ID
	f.mandateID = ids.New("mnd")
	signed, err := shadway.Mandate{ID: f.mandateID, Version: 1, TaskID: f.mandateID, Principal: orgID,
		ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}.Sign(testSigner(t))
	if err != nil {
		t.Fatal(err)
	}
	document, _ := json.Marshal(signed)
	if err := s.CreateMandate(ctx, NewMandate{
		MandateID: f.mandateID, OrgID: orgID, Mode: "live", AgentID: agentID, AgentRevisionID: agentRevisionID,
		Objective: "route me", CreatedBy: actorID, Authority: []byte(`{}`), SignedDocument: document,
		Created: outbox.Event{OrgID: orgID, Mode: "live", MandateID: f.mandateID, Type: outbox.TypeMandateCreated,
			Data: json.RawMessage(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: "created:" + f.mandateID},
	}); err != nil {
		t.Fatal(err)
	}
	seedTask(t, s, orgID, f.mandateID, f.mandateID, 1)
	return f
}

func (f routedFixture) route(onTimeout shadway.OnTimeout) *shadway.ApprovalRoute {
	return &shadway.ApprovalRoute{
		Assignee: shadway.Assignee{Kind: shadway.AssigneeRole, Ref: f.finance},
		Backup:   &shadway.Assignee{Kind: shadway.AssigneePerson, Ref: f.carol}, NotifyAfter: time.Hour,
		Timeout: 4 * time.Hour, OnTimeout: onTimeout,
	}
}

func (f routedFixture) create(t *testing.T, route *shadway.ApprovalRoute, requestedAt time.Time) Approval {
	t.Helper()
	a := approvalFixture(f.mandateID, requestedAt)
	a.ExpiresAt = requestedAt.Add(4 * time.Hour)
	a.ResumeTopic = "approval:" + f.mandateID + ":" + a.ID
	a.Route = route
	a.Audience = []string{"buyer@example.com"}
	a.EventFor = routedTestEvent
	created, _, err := f.store.CreateApproval(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

// recipients lists who an approval's request event was mailed to.
func (f routedFixture) recipients(t *testing.T, approvalID string) []string {
	t.Helper()
	rows, err := f.store.pool.Query(context.Background(), `
		select d.user_id from notification_deliveries d
		  join events e on e.id = d.event_id
		where e.type = 'mandate.approval_requested' and e.data -> 'approval' ->> 'id' = $1
		order by d.user_id`, approvalID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var users []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			t.Fatal(err)
		}
		users = append(users, u)
	}
	return users
}

// routedTestEvent carries the approval id, as the real factories do, so the
// notification fan-out can find the approval's route.
func routedTestEvent(approval Approval) (outbox.Event, error) {
	eventType := outbox.TypeApprovalResolved
	if approval.Status == "pending" {
		eventType = outbox.TypeMandateApprovalRequested
	}
	data, _ := json.Marshal(map[string]any{"approval": map[string]string{"id": approval.ID, "status": approval.Status}})
	return outbox.Event{Type: eventType, Data: data, OccurredAt: approval.UpdatedAt}, nil
}

func TestRoutedApprovalMailsTheAssigneeThenTheBackup(t *testing.T) {
	f := newRoutedFixture(t)
	ctx := context.Background()
	t0 := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	created := f.create(t, f.route(shadway.OnTimeoutSkip), t0)
	if created.Route == nil || created.Route.Route.Assignee.Ref != f.finance || created.Route.Escalated() {
		t.Fatalf("route = %+v", created.Route)
	}

	// Only Finance hears about it, and eve's "off" still means off.
	if got := f.recipients(t, created.ID); !slices.Equal(got, []string{f.ada}) {
		t.Fatalf("mailed %v, want only %s", got, f.ada)
	}

	// The sweep is global, so other workspaces' due routes may ride along;
	// assertions read this approval's own state.
	if _, err := f.store.EscalateDueApprovals(ctx, t0.Add(59*time.Minute), 1000); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetApproval(ctx, created.ID, f.orgID, "live"); got.Route.Escalated() {
		t.Fatal("escalated before the backup was due")
	}
	if _, err := f.store.EscalateDueApprovals(ctx, t0.Add(time.Hour), 1000); err != nil {
		t.Fatal(err)
	}
	if got := f.recipients(t, created.ID); !slices.Equal(got, sorted(f.ada, f.carol)) {
		t.Fatalf("after escalation mailed %v, want Finance and the backup", got)
	}
	got, err := f.store.GetApproval(ctx, created.ID, f.orgID, "live")
	if err != nil || got.Route == nil || !got.Route.Escalated() {
		t.Fatalf("escalated approval = %+v, %v", got.Route, err)
	}
	first := *got.Route.EscalatedAt
	if _, err := f.store.EscalateDueApprovals(ctx, t0.Add(2*time.Hour), 1000); err != nil {
		t.Fatal(err)
	}
	if again, _ := f.store.GetApproval(ctx, created.ID, f.orgID, "live"); !again.Route.EscalatedAt.Equal(first) {
		t.Fatal("a route escalated twice")
	}

	// An unrouted approval keeps the old fan-out: every member with a
	// matching preference.
	unrouted := f.create(t, nil, t0)
	if got := f.recipients(t, unrouted.ID); !slices.Equal(got, sorted(f.ada, f.carol, f.dave)) {
		t.Fatalf("unrouted mailed %v", got)
	}
}

// Several workers sweep at once: each due route escalates exactly once, and a
// route whose approval was already decided is settled, never escalated.
func TestEscalationIsExactlyOnceUnderConcurrency(t *testing.T) {
	f := newRoutedFixture(t)
	ctx := context.Background()
	t0 := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	var open []string
	for i := range 6 {
		a := f.create(t, f.route(shadway.OnTimeoutSkip), t0.Add(time.Duration(i)*time.Second))
		if i%2 == 0 {
			open = append(open, a.ID)
			continue
		}
		if _, err := f.store.ResolveApproval(ctx, a.ID, f.orgID, "live", ApprovalResolution{
			Status: "rejected", Decision: []byte(`{"outcome":"rejected"}`), At: t0.Add(time.Minute),
		}, routedTestEvent); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.store.EscalateDueApprovals(ctx, t0.Add(2*time.Hour), 2); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	f.store.EscalateDueApprovals(ctx, t0.Add(2*time.Hour), 100)

	var escalated, settled int
	if err := f.store.pool.QueryRow(ctx, `
		select count(*) filter (where escalated_at is not null), count(*) filter (where settled_at is not null)
		from approval_routes where org_id = $1`, f.orgID).Scan(&escalated, &settled); err != nil {
		t.Fatal(err)
	}
	if escalated != len(open) || settled != 6-len(open) {
		t.Fatalf("escalated = %d, settled = %d", escalated, settled)
	}
}

// A person's answer and the skip rule race at the deadline. Whichever wins,
// both sides agree on the outcome: the skip reports the answer that beat it,
// and an answer after a skip is refused.
func TestSkipAndResolveAgreeUnderRace(t *testing.T) {
	f := newRoutedFixture(t)
	ctx := context.Background()
	t0 := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	for i := range 12 {
		a := f.create(t, f.route(shadway.OnTimeoutSkip), t0.Add(time.Duration(i)*time.Second))
		var (
			wg        sync.WaitGroup
			skipState string
			skipErr   error
			resolved  ApprovalResolutionWrite
			resolvErr error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			skipState, skipErr = f.store.SkipApproval(ctx, a.NotificationKey, a.ExpiresAt, routedTestEvent)
		}()
		go func() {
			defer wg.Done()
			// After the deadline: a ruled route still accepts the answer.
			resolved, resolvErr = f.store.ResolveApproval(ctx, a.ID, f.orgID, "live", ApprovalResolution{
				Status: "approved", Decision: []byte(`{"outcome":"approved"}`), At: a.ExpiresAt.Add(time.Second),
			}, routedTestEvent)
		}()
		wg.Wait()
		if skipErr != nil {
			t.Fatal(skipErr)
		}
		final, err := f.store.GetApproval(ctx, a.ID, f.orgID, "live")
		if err != nil {
			t.Fatal(err)
		}
		if skipState != final.Status {
			t.Fatalf("skip reported %q, approval is %q", skipState, final.Status)
		}
		switch final.Status {
		case "approved":
			if resolvErr != nil || resolved.Approval.Status != "approved" {
				t.Fatalf("approved but resolve = %+v, %v", resolved, resolvErr)
			}
		case "skipped":
			if !errors.Is(resolvErr, ErrApprovalNotPending) {
				t.Fatalf("skipped but resolve = %+v, %v", resolved, resolvErr)
			}
		default:
			t.Fatalf("final status %q", final.Status)
		}
		var events int
		if err := f.store.pool.QueryRow(ctx, `select count(*) from events where dedupe_key = $1`, "approval.resolved:"+a.ID).Scan(&events); err != nil || events != 1 {
			t.Fatalf("resolution events = %d, %v", events, err)
		}
	}
}

func TestExtendApprovalMovesOnlyAPendingDeadline(t *testing.T) {
	f := newRoutedFixture(t)
	ctx := context.Background()
	t0 := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	a := f.create(t, f.route(shadway.OnTimeoutWait), t0)
	until := a.ExpiresAt.Add(4 * time.Hour)
	if state, err := f.store.ExtendApproval(ctx, a.NotificationKey, until); err != nil || state != "pending" {
		t.Fatalf("extend = %q, %v", state, err)
	}
	got, _ := f.store.GetApproval(ctx, a.ID, f.orgID, "live")
	if !got.ExpiresAt.Equal(until) {
		t.Fatalf("expires_at = %s, want %s", got.ExpiresAt, until)
	}
	if _, err := f.store.ResolveApproval(ctx, a.ID, f.orgID, "live", ApprovalResolution{
		Status: "approved", Decision: []byte(`{"outcome":"approved"}`), At: until.Add(-time.Minute),
	}, routedTestEvent); err != nil {
		t.Fatal(err)
	}
	if state, err := f.store.ExtendApproval(ctx, a.NotificationKey, until.Add(time.Hour)); err != nil || state != "approved" {
		t.Fatalf("extend after answer = %q, %v", state, err)
	}
	if _, err := f.store.ExtendApproval(ctx, "notify:missing", until); !errors.Is(err, ErrNotFound) {
		t.Fatalf("extend missing = %v", err)
	}
}

func TestRoleWithPendingAsksCannotBeDeleted(t *testing.T) {
	f := newRoutedFixture(t)
	ctx := context.Background()
	a := f.create(t, f.route(shadway.OnTimeoutSkip), time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC))
	if err := f.store.DeleteWorkspaceRole(ctx, f.finance, f.orgID, "live"); !errors.Is(err, ErrRoleInUse) {
		t.Fatalf("delete with a pending ask = %v", err)
	}
	if _, err := f.store.SkipApproval(ctx, a.NotificationKey, a.ExpiresAt, routedTestEvent); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DeleteWorkspaceRole(ctx, f.finance, f.orgID, "live"); err != nil {
		t.Fatalf("delete after the ask closed = %v", err)
	}
}

// An operation's approval need is routed by the same signed routing as the
// loop's own pauses, and a skip route gives an open-ended need its deadline.
func TestApprovalNeedIsRoutedByTheSignedMandate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	doc, _ := json.Marshal(map[string]any{"id": mandateID, "approvals": shadway.ApprovalRouting{Routes: []shadway.ApprovalRoute{{
		Assignee: shadway.Assignee{Kind: shadway.AssigneePerson, Ref: "user_ops"}, Timeout: time.Hour, OnTimeout: shadway.OnTimeoutSkip,
	}}}})
	var actor string
	if err := s.pool.QueryRow(ctx, `select created_by from mandates where id = $1`, mandateID).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		values ($1, 2, $2, 'test', '{}', $3, $4)`, mandateID, orgID, doc, actor); err != nil {
		t.Fatal(err)
	}
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	// Leave nothing leasable behind: other packages' tests lease from the same
	// database in small batches.
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `update operations set status = 'canceled' where id = $1`, op.ID)
	})
	need, err := s.RaiseInvocationNeed(ctx, InvocationNeed{OperationID: op.ID, Kind: NeedApproval, Question: "approve", ActionDigest: "d"})
	if err != nil {
		t.Fatal(err)
	}
	if need.ExpiresAt == nil || !need.ExpiresAt.Equal(need.RequestedAt.Add(time.Hour)) {
		t.Fatalf("need expiry = %v, want the route timeout", need.ExpiresAt)
	}
	rec, err := s.NeedRoute(ctx, need.ID)
	if err != nil || rec.Route.Assignee.Ref != "user_ops" {
		t.Fatalf("need route = %+v, %v", rec, err)
	}
}
