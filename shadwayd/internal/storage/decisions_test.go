package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

func decisionFixture(taskID string, requestedAt time.Time, n int) NewApproval {
	a := approvalFixture(taskID, requestedAt)
	key := "decision:" + taskID + ":" + strconv.Itoa(n)
	a.Kind = ApprovalKindDecision
	a.Question = "Priya can only do Oct 20. Book it?"
	a.Action = []byte(`{"capability":"decision","arguments":{},"consequence":""}`)
	a.ResumeTopic = key
	a.NotificationKey = key
	a.Prompt = []byte(`{"headline":"Priya can only do Oct 20. Book it?","choices":[{"id":"1","label":"Offer Thursday"},{"id":"2","label":"Book Oct 20"}]}`)
	return a
}

// decisionTestWake wakes the task's await topic, keyed by the decision.
func decisionTestWake(a Approval) (*WorkflowWake, error) {
	return &WorkflowWake{
		WorkflowID: a.WorkflowID, Topic: "await:" + a.WorkflowID,
		IdempotencyKey: "decision:" + a.ID, Payload: []byte(`{"approved":true}`),
	}, nil
}

func countWakes(t *testing.T, store *Store, workflowID string) int {
	t.Helper()
	var n int
	if err := store.pool.QueryRow(context.Background(),
		`select count(*) from workflow_wakes where workflow_id = $1`, workflowID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestDecisionLeavesTheJobRunning proves asking does not pause the mandate,
// replays are one question, and a job may hold only MaxOpenDecisions at once.
func TestDecisionLeavesTheJobRunning(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedApprovalMandate(t, store)
	now := time.Now().UTC()

	first, created, err := store.CreateApproval(ctx, decisionFixture(mandateID, now, 0))
	if err != nil || !created {
		t.Fatalf("create: created=%v err=%v", created, err)
	}
	if first.Kind != ApprovalKindDecision || len(first.Prompt) == 0 {
		t.Fatalf("decision = %+v", first)
	}
	head, err := store.GetMandate(ctx, mandateID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.CurrentApprovalID != nil || head.Status == "needs_approval" {
		t.Fatalf("a decision paused the job: %+v", head)
	}

	replay := decisionFixture(mandateID, now, 0)
	again, created, err := store.CreateApproval(ctx, replay)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("replay: id=%s created=%v err=%v, want %s", again.ID, created, err, first.ID)
	}

	for n := 1; n < MaxOpenDecisions; n++ {
		if _, _, err := store.CreateApproval(ctx, decisionFixture(mandateID, now, n)); err != nil {
			t.Fatalf("decision %d: %v", n, err)
		}
	}
	if _, _, err := store.CreateApproval(ctx, decisionFixture(mandateID, now, MaxOpenDecisions)); !errors.Is(err, ErrTooManyDecisions) {
		t.Fatalf("over the cap: err = %v, want ErrTooManyDecisions", err)
	}
	// A replay at the cap is still the same question, not a refusal.
	if _, _, err := store.CreateApproval(ctx, decisionFixture(mandateID, now, 0)); err != nil {
		t.Fatalf("replay at the cap: %v", err)
	}
}

// TestDecisionAnswerWakesTheJobOnce proves the answer and the job's wake commit
// together, and a second answer changes nothing.
func TestDecisionAnswerWakesTheJobOnce(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedApprovalMandate(t, store)
	now := time.Now().UTC()
	d, _, err := store.CreateApproval(ctx, decisionFixture(mandateID, now, 0))
	if err != nil {
		t.Fatal(err)
	}

	answer := []byte(`{"choice_id":"1","channel":"app"}`)
	write, err := store.ResolveApproval(ctx, d.ID, orgID, "test", ApprovalResolution{
		Status: "approved", Decision: []byte(`{"outcome":"approved"}`), At: now.Add(time.Minute),
		Answer: answer, WakeFor: decisionTestWake,
	}, approvalTestEvent)
	if err != nil {
		t.Fatal(err)
	}
	if !write.Applied || string(write.Approval.Answer) == "" {
		t.Fatalf("resolve = %+v", write)
	}
	if n := countWakes(t, store, mandateID); n != 1 {
		t.Fatalf("wakes = %d, want 1", n)
	}

	_, err = store.ResolveApproval(ctx, d.ID, orgID, "test", ApprovalResolution{
		Status: "approved", Decision: []byte(`{"outcome":"approved"}`), At: now.Add(2 * time.Minute),
		Answer: []byte(`{"choice_id":"2","channel":"email"}`), WakeFor: decisionTestWake,
	}, approvalTestEvent)
	if err != nil {
		t.Fatalf("same outcome replays quietly: %v", err)
	}
	got, err := store.GetApproval(ctx, d.ID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Answer) != string(write.Approval.Answer) {
		t.Fatalf("second answer overwrote the first: %s", got.Answer)
	}
	if n := countWakes(t, store, mandateID); n != 1 {
		t.Fatalf("wakes after a second answer = %d, want 1", n)
	}
}

// TestExpireDueDecisions proves the sweep closes overdue decisions with a wake,
// leaves current ones, and cancels those of a job that already ended.
func TestExpireDueDecisions(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	_, mandateID := seedApprovalMandate(t, store)
	_, endedID := seedApprovalMandate(t, store)
	now := time.Now().UTC()

	due := decisionFixture(mandateID, now.Add(-2*time.Hour), 0)
	due.ExpiresAt = now.Add(-time.Hour)
	current := decisionFixture(mandateID, now, 1)
	current.ExpiresAt = now.Add(time.Hour)
	orphan := decisionFixture(endedID, now.Add(-2*time.Hour), 0)
	orphan.ExpiresAt = now.Add(-time.Hour)
	var made []Approval
	for _, a := range []NewApproval{due, current, orphan} {
		row, _, err := store.CreateApproval(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, row)
	}
	if _, err := store.pool.Exec(ctx, `update mandates set status = 'completed' where id = $1`, endedID); err != nil {
		t.Fatal(err)
	}

	closed, err := store.ExpireDueDecisions(ctx, now, 10, approvalTestEvent, decisionTestWake)
	if err != nil {
		t.Fatal(err)
	}
	if closed != 2 {
		t.Fatalf("closed = %d, want 2", closed)
	}
	for i, want := range []string{"expired", "pending", "canceled"} {
		got, err := store.GetApproval(ctx, made[i].ID, made[i].OrgID, "test")
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != want {
			t.Fatalf("decision %d status = %q, want %q", i, got.Status, want)
		}
	}
	if n := countWakes(t, store, mandateID); n != 1 {
		t.Fatalf("wakes for the running job = %d, want 1", n)
	}
	if n := countWakes(t, store, endedID); n != 0 {
		t.Fatalf("woke a finished job %d times", n)
	}
}

// TestNeedsYouListAndCount proves the list filters by kind and carries the
// job's title, and that a question from a job that already ended is neither
// listed nor counted.
func TestNeedsYouListAndCount(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, running := seedApprovalMandate(t, store)
	now := time.Now().UTC()
	if _, err := store.pool.Exec(ctx, `update mandates set metadata = '{"title":"Schedule final interviews"}' where id = $1`, running); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateApproval(ctx, approvalFixture(running, now)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateApproval(ctx, decisionFixture(running, now, 0)); err != nil {
		t.Fatal(err)
	}

	// A second job in the same workspace asks, then ends.
	ended := ids.New("mnd")
	seedSiblingMandate(t, store, orgID, running, ended)
	if _, _, err := store.CreateApproval(ctx, decisionFixture(ended, now, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `update mandates set status = 'completed' where id = $1`, ended); err != nil {
		t.Fatal(err)
	}

	count, err := store.CountPendingApprovals(ctx, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if count.Action != 1 || count.Decision != 1 || count.Total() != 2 {
		t.Fatalf("count = %+v, want one action and one live decision", count)
	}
	list, err := store.ListApprovals(ctx, orgID, "test", ApprovalFilter{Statuses: []string{"pending"}, Kinds: []string{ApprovalKindDecision}}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].MandateID != running || list[0].MandateTitle != "Schedule final interviews" {
		t.Fatalf("list = %+v", list)
	}
}

// seedSiblingMandate creates mandateID in orgID with the same agent and
// creator as like.
func seedSiblingMandate(t *testing.T, store *Store, orgID, like, mandateID string) {
	t.Helper()
	ctx := context.Background()
	var agentID, revID, actorID string
	if err := store.pool.QueryRow(ctx, `select agent_id, agent_revision_id, created_by from mandates where id = $1`, like).
		Scan(&agentID, &revID, &actorID); err != nil {
		t.Fatal(err)
	}
	signed, err := shadway.Mandate{
		ID: mandateID, Version: 1, TaskID: mandateID, Principal: orgID,
		ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}.Sign(testSigner(t))
	if err != nil {
		t.Fatal(err)
	}
	document, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateMandate(ctx, NewMandate{
		MandateID: mandateID, OrgID: orgID, Mode: "test", AgentID: agentID,
		AgentRevisionID: revID, Objective: "another job", CreatedBy: actorID,
		Authority: []byte(`{}`), SignedDocument: document,
		Created: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: mandateID,
			Type: outbox.TypeMandateCreated, Data: json.RawMessage(`{}`),
			OccurredAt: time.Now().UTC(), DedupeKey: "created:" + mandateID,
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOutsideRecipientReadsOnlyOutsideQuestions(t *testing.T) {
	ev := func(data string) outbox.Event { return outbox.Event{Data: json.RawMessage(data)} }
	cases := []struct {
		name string
		data string
		want string
	}{
		{name: "outside", data: `{"approval":{"kind":"decision","prompt":{"headline":"h","to":{"email":" Greta@Northwind.com "}}}}`, want: "greta@northwind.com"},
		{name: "member question", data: `{"approval":{"kind":"decision","prompt":{"headline":"h"}}}`},
		{name: "action approval", data: `{"approval":{"kind":"action","prompt":{"to":{"email":"x@y.com"}}}}`},
		{name: "garbage", data: `nope`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outsideRecipient(ev(tc.data)); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
