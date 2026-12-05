package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

func TestApprovalCreationIsAtomicScopedAndIdempotent(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedApprovalMandate(t, store)
	requestedAt := time.Date(2026, 8, 18, 14, 0, 0, 0, time.UTC)
	newApproval := approvalFixture(mandateID, requestedAt)

	created, applied, err := store.CreateApproval(ctx, newApproval)
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if !applied || created.Status != "pending" {
		t.Fatalf("created = %+v, applied = %v", created, applied)
	}

	replay := newApproval
	replay.ID = ids.New("apr")
	replayed, applied, err := store.CreateApproval(ctx, replay)
	if err != nil {
		t.Fatalf("CreateApproval replay: %v", err)
	}
	if applied || replayed.ID != created.ID {
		t.Fatalf("replay = %s, applied = %v; want %s, false", replayed.ID, applied, created.ID)
	}

	head, err := store.GetMandate(ctx, mandateID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != "needs_approval" || head.CurrentApprovalID == nil ||
		*head.CurrentApprovalID != created.ID {
		t.Fatalf("mandate approval projection = %+v", head)
	}
	foreignOrg := ids.New("org")
	if err := store.CreateOrganization(ctx, foreignOrg, "Foreign", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetApproval(ctx, created.ID, foreignOrg, "test"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant get error = %v, want ErrNotFound", err)
	}

	var eventCount int
	if err := store.pool.QueryRow(ctx,
		`select count(*) from events where mandate_id = $1 and type = 'mandate.approval_requested'`,
		mandateID,
	).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("approval request events = %d, want 1", eventCount)
	}
}

func TestApprovalResolutionSerializesConflictsAndStoresOnlyCiphertext(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedApprovalMandate(t, store)
	requestedAt := time.Date(2026, 8, 18, 14, 0, 0, 0, time.UTC)
	created, _, err := store.CreateApproval(ctx, approvalFixture(mandateID, requestedAt))
	if err != nil {
		t.Fatal(err)
	}

	statuses := []string{"approved", "rejected"}
	errs := make([]error, len(statuses))
	writes := make([]ApprovalResolutionWrite, len(statuses))
	var wg sync.WaitGroup
	for i, status := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			writes[i], errs[i] = store.ResolveApproval(
				ctx,
				created.ID,
				orgID,
				"test",
				ApprovalResolution{
					Status: status, Decision: []byte(`{"outcome":"` + status + `"}`),
					At: requestedAt.Add(time.Minute),
				},
				approvalTestEvent,
			)
		}()
	}
	wg.Wait()

	winners := 0
	conflicts := 0
	for i := range statuses {
		switch {
		case errs[i] == nil && writes[i].Applied:
			winners++
		case errors.Is(errs[i], ErrApprovalNotPending):
			conflicts++
		default:
			t.Fatalf("resolution %s = %+v, %v", statuses[i], writes[i], errs[i])
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("winners = %d, conflicts = %d; want 1, 1", winners, conflicts)
	}

	var eventCount int
	if err := store.pool.QueryRow(ctx,
		`select count(*) from events where mandate_id = $1 and type = 'approval.resolved'`,
		mandateID,
	).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("resolution events = %d, want 1", eventCount)
	}

	_, secondMandateID := seedApprovalMandate(t, store)
	second, _, err := store.CreateApproval(ctx, approvalFixture(secondMandateID, requestedAt))
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("not-the-plaintext-otp")
	if _, err := store.ResolveApproval(
		ctx,
		second.ID,
		second.OrgID,
		"test",
		ApprovalResolution{
			Status: "approved", Decision: []byte(`{"outcome":"approved"}`),
			InputCiphertext: secret, InputExpiresAt: requestedAt.Add(time.Hour),
			At: requestedAt.Add(time.Minute),
		},
		approvalTestEvent,
	); err != nil {
		t.Fatal(err)
	}
	var stored []byte
	if err := store.pool.QueryRow(ctx,
		`select ciphertext from approval_inputs where approval_id = $1`,
		second.ID,
	).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, secret) {
		t.Fatal("storage changed the already-encrypted input")
	}
}

func TestApprovalResolutionFailsClosedAfterExpiry(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedApprovalMandate(t, store)
	requestedAt := time.Date(2026, 8, 18, 14, 0, 0, 0, time.UTC)
	created, _, err := store.CreateApproval(ctx, approvalFixture(mandateID, requestedAt))
	if err != nil {
		t.Fatal(err)
	}

	write, err := store.ResolveApproval(
		ctx,
		created.ID,
		orgID,
		"test",
		ApprovalResolution{
			Status: "approved", Decision: []byte(`{"outcome":"approved"}`),
			InputCiphertext: []byte("must-not-store"),
			InputExpiresAt:  requestedAt.Add(2 * time.Hour),
			At:              created.ExpiresAt,
		},
		approvalTestEvent,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !write.Applied || write.Approval.Status != "expired" || len(write.Approval.Decision) != 0 {
		t.Fatalf("expired resolution = %+v", write)
	}
	hasInput, err := store.HasApprovalInput(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hasInput {
		t.Fatal("expired approval retained submitted input")
	}
}

func TestCancelMandateCancelsPendingApprovalAtomically(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedApprovalMandate(t, store)
	at := time.Date(2026, 8, 18, 14, 0, 0, 0, time.UTC)
	approval, _, err := store.CreateApproval(ctx, approvalFixture(mandateID, at))
	if err != nil {
		t.Fatal(err)
	}
	applied, err := store.CancelMandate(ctx, MandateCommand{
		MandateID: mandateID, OrgID: orgID, Mode: "test", ExpectedStatus: "needs_approval",
		Summary: "Canceled by operator.", At: at.Add(time.Minute),
		Event: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: mandateID,
			Type: outbox.TypeMandateStatusChanged, Data: json.RawMessage(`{}`),
			OccurredAt: at.Add(time.Minute),
		},
		ApprovalEventFor: approvalTestEvent,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !applied {
		t.Fatal("cancel command did not apply")
	}
	closed, err := store.GetApproval(ctx, approval.ID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if closed.Status != "canceled" {
		t.Fatalf("approval status = %q, want canceled", closed.Status)
	}
	head, err := store.GetMandate(ctx, mandateID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != "canceled" || head.CurrentApprovalID != nil {
		t.Fatalf("canceled mandate = %+v", head)
	}
}

func seedApprovalMandate(t *testing.T, store *Store) (string, string) {
	t.Helper()
	ctx := context.Background()
	orgID, actorID, agentID, agentRevisionID := seedAgentFor(t, store)
	mandateID := ids.New("mnd")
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
		AgentRevisionID: agentRevisionID, Objective: "secure approval", CreatedBy: actorID,
		Authority: []byte(`{}`), SignedDocument: document,
		Created: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: mandateID,
			Type: outbox.TypeMandateCreated, Data: json.RawMessage(`{}`),
			OccurredAt: time.Now().UTC(), DedupeKey: "created:" + mandateID,
		},
	}); err != nil {
		t.Fatal(err)
	}
	return orgID, mandateID
}

func approvalFixture(taskID string, requestedAt time.Time) NewApproval {
	id := ids.New("apr")
	return NewApproval{
		ID: id, TaskID: taskID,
		Question:     "Approve this exact action?",
		Action:       []byte(`{"capability":"email.send","arguments":{"to":"buyer@example.com"},"consequence":"Send the quote."}`),
		ActionDigest: strings.Repeat("0", 64),
		WorkflowID:   taskID, ResumeTopic: "approval:" + taskID + ":0:0",
		RequestedAt: requestedAt, ExpiresAt: requestedAt.Add(time.Hour),
		Metadata: []byte(`{}`), NotificationKey: "notify:" + id,
		EventFor: approvalTestEvent,
	}
}

func approvalTestEvent(approval Approval) (outbox.Event, error) {
	eventType := outbox.TypeApprovalResolved
	if approval.Status == "pending" {
		eventType = outbox.TypeMandateApprovalRequested
	}
	return outbox.Event{
		Type: eventType, Data: json.RawMessage(`{}`),
		OccurredAt: approval.UpdatedAt,
	}, nil
}
