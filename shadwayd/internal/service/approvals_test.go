package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeApprovalWaker struct {
	calls  int
	signal agent.Signal
	key    string
	err    error
}

type fakeDisclosureApprover struct {
	approved []protecteddata.DisclosureIntent
	denied   []protecteddata.DisclosureIntent
	remember bool
}

func (f *fakeDisclosureApprover) ApproveDisclosure(_ context.Context, intent protecteddata.DisclosureIntent, _, _ string, remember bool) (protecteddata.Authorization, error) {
	f.approved = append(f.approved, intent)
	f.remember = remember
	return protecteddata.Authorization{ID: "pauth_approved"}, nil
}

func (f *fakeDisclosureApprover) DenyDisclosure(_ context.Context, intent protecteddata.DisclosureIntent, _, _ string) (protecteddata.Authorization, error) {
	f.denied = append(f.denied, intent)
	return protecteddata.Authorization{ID: "pauth_denied"}, nil
}

func (f *fakeApprovalWaker) WakeApproval(
	_ context.Context,
	_ string,
	_ string,
	signal agent.Signal,
	idempotencyKey string,
) error {
	f.calls++
	f.signal = signal
	f.key = idempotencyKey
	return f.err
}

func TestResolveApprovalEncryptsInputOutsideWorkflowAndIsReplaySafe(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "send the exact approved quote",
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 8, 13, 12, 5, 0, 0, time.UTC)
	notification := shadway.Notification{
		IdempotencyKey: "approval:" + mandate.ID + ":0:0",
		Body:           "Approve sending this quote?",
		Meta: map[string]string{
			"task_id": mandate.ID, "workflow_id": mandate.ID, "resume_topic": "approval:" + mandate.ID + ":0:0",
			"action":        `{"capability":"email.send","arguments":{"to":"buyer@example.com"},"consequence":"Send quote."}`,
			"action_digest": strings.Repeat("0", 64),
			"requested_at":  now.Add(-time.Minute).Format(time.RFC3339Nano),
			"expires_at":    now.Add(time.Hour).Format(time.RFC3339Nano),
		},
	}
	if err := runtimeadapt.NewApprovalNotifier(store).Notify(ctx, notification); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListApprovals(ctx, orgID, "test", storage.ApprovalFilter{}, 10, nil, nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("approvals = %d, %v", len(rows), err)
	}

	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	waker := new(fakeApprovalWaker)
	approvals := service.NewApprovals(store, cipher, fixedClock{t: now}, waker, nil, nil)
	resolved, err := approvals.ResolveApproval(
		ctx,
		orgID,
		"test",
		service.Decider{ActorID: actorID},
		rows[0].ID,
		true,
		"Verified by the operator.",
		map[string]string{"otp": "123456"},
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != "approved" || waker.calls != 1 || !waker.signal.Approved {
		t.Fatalf("resolved = %+v, wake = %+v", resolved, waker)
	}
	if waker.signal.InputRef != resolved.ID || waker.signal.Data != nil {
		t.Fatalf("durable signal leaked or omitted input reference: %+v", waker.signal)
	}
	if waker.key != "approval.resolved:"+resolved.ID {
		t.Fatalf("wake key = %q", waker.key)
	}

	storedInput, err := store.GetApprovalInput(ctx, resolved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(storedInput.Ciphertext, []byte("123456")) ||
		bytes.Contains(storedInput.Ciphertext, []byte("otp")) {
		t.Fatal("approval input ciphertext contains plaintext")
	}

	// A retry returns the first decision and does not emit a second wake or
	// replace the one-use input.
	if _, err := approvals.ResolveApproval(
		ctx, orgID, "test", service.Decider{ActorID: actorID}, resolved.ID, true, "different replay text", nil, false,
	); err != nil {
		t.Fatal(err)
	}
	if waker.calls != 1 {
		t.Fatalf("wake calls after replay = %d, want 1", waker.calls)
	}
	if _, err := approvals.ResolveApproval(
		ctx, orgID, "test", service.Decider{ActorID: actorID}, resolved.ID, false, "conflicting outcome", nil, false,
	); err == nil {
		t.Fatal("conflicting resolution overwrote the first decision")
	}

	inputResolver := runtimeadapt.NewApprovalInputs(store, cipher, fixedClock{t: now})
	values, err := inputResolver.ResolveEphemeral(ctx, resolved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if values["otp"] != "123456" {
		t.Fatalf("resolved input = %v", values)
	}
	if err := inputResolver.DeleteEphemeral(ctx, resolved.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetApprovalInput(ctx, resolved.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("deleted input error = %v, want ErrNotFound", err)
	}
}

func TestResolveApprovalAuthorizesPendingProtectedDisclosure(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "verify identity",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 13, 12, 5, 0, 0, time.UTC)
	pending := []shadway.PendingProtectedDisclosure{{
		ParamKey: "ssn", Alias: "identity_ssn",
		Intent: protecteddata.DisclosureIntent{
			ValueID: "prv_1", MandateID: mandate.ID, TaskID: mandate.ID,
			ParentOperationID: "op_1", ChildOperationID: "op_1",
			Capability: "verify.identity", Sink: protecteddata.SinkAPIField,
			Destination: "buyer@example.com", Field: "ssn", Projection: protecteddata.ProjectionFull,
		},
	}}
	pendingJSON, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	notification := shadway.Notification{
		IdempotencyKey: "approval:" + mandate.ID + ":0:0", Body: "Approve identity disclosure?",
		Meta: map[string]string{
			"task_id": mandate.ID, "workflow_id": mandate.ID, "resume_topic": "approval:" + mandate.ID + ":0:0",
			"action":        `{"capability":"verify.identity","arguments":{"ssn":"[redacted]"},"consequence":"requirements:protected_disclosure"}`,
			"action_digest": strings.Repeat("1", 64), "requested_at": now.Add(-time.Minute).Format(time.RFC3339Nano),
			"expires_at": now.Add(time.Hour).Format(time.RFC3339Nano), "protected_disclosures": string(pendingJSON),
		},
	}
	if err := runtimeadapt.NewApprovalNotifier(store).Notify(ctx, notification); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListApprovals(ctx, orgID, "test", storage.ApprovalFilter{}, 10, nil, nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("approvals = %d, %v", len(rows), err)
	}
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	waker := new(fakeApprovalWaker)
	broker := new(fakeDisclosureApprover)
	approvals := service.NewApprovals(store, cipher, fixedClock{t: now}, waker, nil, broker)
	if _, err := approvals.ResolveApproval(ctx, orgID, "test", service.Decider{ActorID: actorID}, rows[0].ID, true, "approved", nil, true); err != nil {
		t.Fatal(err)
	}
	if len(broker.approved) != 1 || !broker.remember || len(broker.denied) != 0 {
		t.Fatalf("broker = %+v", broker)
	}
	if got := waker.signal.ProtectedDisclosures; len(got) != 1 || got[0].AuthorizationID != "pauth_approved" || got[0].Alias != "identity_ssn" {
		t.Fatalf("protected signal = %+v", got)
	}

	notification.IdempotencyKey = "approval:" + mandate.ID + ":0:1"
	notification.Meta["resume_topic"] = notification.IdempotencyKey
	if err := runtimeadapt.NewApprovalNotifier(store).Notify(ctx, notification); err != nil {
		t.Fatal(err)
	}
	rows, err = store.ListApprovals(ctx, orgID, "test", storage.ApprovalFilter{Statuses: []string{"pending"}}, 10, nil, nil)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending approvals = %d, %v", len(rows), err)
	}
	if _, err := approvals.ResolveApproval(ctx, orgID, "test", service.Decider{ActorID: actorID}, rows[0].ID, false, "declined", nil, false); err != nil {
		t.Fatal(err)
	}
	if len(broker.denied) != 1 || waker.signal.Approved || len(waker.signal.ProtectedDisclosures) != 0 {
		t.Fatalf("deny broker = %+v, signal = %+v", broker, waker.signal)
	}
}

func TestApprovalInputPurposeCannotBeRebound(t *testing.T) {
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x6b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := json.Marshal(map[string]string{"otp": "123456"})
	if err != nil {
		t.Fatal(err)
	}
	approvalID := ids.New("apr")
	blob, err := cipher.SealFor(secrets.ApprovalInputPurpose("org_a", "test", approvalID), plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cipher.OpenFor(
		secrets.ApprovalInputPurpose("org_b", "test", approvalID),
		blob,
	); err == nil {
		t.Fatal("ciphertext was accepted under a different tenant")
	}
}

// A routed approval raised by the runtime is decided only by its assignee: a
// member outside the route is refused before anything changes, and the
// assignee's answer resumes the run as before.
func TestRoutedApprovalIsDecidedOnlyByItsAssignee(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "send the exact approved quote",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 13, 12, 5, 0, 0, time.UTC)
	route, _ := json.Marshal(shadway.ApprovalRoute{
		Assignee: shadway.Assignee{Kind: shadway.AssigneePerson, Ref: "user_finance"},
		Timeout:  time.Hour, OnTimeout: shadway.OnTimeoutSkip,
	})
	if err := runtimeadapt.NewApprovalNotifier(store).Notify(ctx, shadway.Notification{
		IdempotencyKey: "approval:" + mandate.ID + ":0:0",
		Body:           "Approve sending this quote?",
		Meta: map[string]string{
			"task_id": mandate.ID, "workflow_id": mandate.ID, "resume_topic": "approval:" + mandate.ID + ":0:0",
			"action":        `{"capability":"email.send","arguments":{"to":"buyer@example.com"},"consequence":"Send quote."}`,
			"action_digest": strings.Repeat("0", 64),
			"requested_at":  now.Add(-time.Minute).Format(time.RFC3339Nano),
			"expires_at":    now.Add(time.Hour).Format(time.RFC3339Nano),
			"route":         string(route),
			"audience":      `["buyer@example.com"]`,
		},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListApprovals(ctx, orgID, "test", storage.ApprovalFilter{}, 10, nil, nil)
	if err != nil || len(rows) != 1 || rows[0].Route == nil {
		t.Fatalf("approvals = %+v, %v", rows, err)
	}
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	waker := new(fakeApprovalWaker)
	approvals := service.NewApprovals(store, cipher, fixedClock{t: now}, waker, nil, nil)

	if _, err := approvals.ResolveApproval(ctx, orgID, "test", service.Decider{ActorID: actorID, UserID: "user_other"},
		rows[0].ID, true, "", nil, false); !errors.Is(err, service.ErrNotAssignee) {
		t.Fatalf("outsider resolve = %v, want ErrNotAssignee", err)
	}
	if waker.calls != 0 {
		t.Fatal("a refused decision woke the run")
	}
	resolved, err := approvals.ResolveApproval(ctx, orgID, "test", service.Decider{ActorID: actorID, UserID: "user_finance"},
		rows[0].ID, true, "", nil, false)
	if err != nil || resolved.Status != "approved" || waker.calls != 1 {
		t.Fatalf("assignee resolve = %+v, %v (wakes %d)", resolved, err, waker.calls)
	}
}

// Approve-all decides each approval exactly as approving it alone would: its
// own route check, its own replay, and one item's refusal never blocks the
// rest.
func TestApproveAllReportsEachApprovalOnItsOwn(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	now := time.Date(2026, 8, 13, 12, 5, 0, 0, time.UTC)
	notifier := runtimeadapt.NewApprovalNotifier(store)
	raise := func(routedTo, extraKey, extraValue string) string {
		mandate, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "batch"})
		if err != nil {
			t.Fatal(err)
		}
		meta := map[string]string{
			"task_id": mandate.ID, "workflow_id": mandate.ID, "resume_topic": "approval:" + mandate.ID + ":0:0",
			"action":        `{"capability":"email.send","arguments":{"to":"buyer@example.com"},"consequence":"Send quote."}`,
			"action_digest": strings.Repeat("0", 64),
			"requested_at":  now.Add(-time.Minute).Format(time.RFC3339Nano),
			"expires_at":    now.Add(time.Hour).Format(time.RFC3339Nano),
		}
		if routedTo != "" {
			route, _ := json.Marshal(shadway.ApprovalRoute{Assignee: shadway.Assignee{Kind: shadway.AssigneePerson, Ref: routedTo}})
			meta["route"] = string(route)
		}
		if extraKey != "" {
			meta[extraKey] = extraValue
		}
		if err := notifier.Notify(ctx, shadway.Notification{IdempotencyKey: "approval:" + mandate.ID + ":0:0", Body: "Approve?", Meta: meta}); err != nil {
			t.Fatal(err)
		}
		rows, err := store.ListApprovals(ctx, orgID, "test", storage.ApprovalFilter{Mandate: mandate.ID}, 1, nil, nil)
		if err != nil || len(rows) != 1 {
			t.Fatalf("approval for %s: %v", mandate.ID, err)
		}
		return rows[0].ID
	}
	mine := raise("user_me", "", "")
	theirs := raise("user_them", "", "")
	asks := raise("", "kind", "input_request")
	rejected := raise("", "", "")
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	waker := new(fakeApprovalWaker)
	approvals := service.NewApprovals(store, cipher, fixedClock{t: now}, waker, nil, nil)
	me := service.Decider{ActorID: actorID, UserID: "user_me"}
	if _, err := approvals.ResolveApproval(ctx, orgID, "test", me, rejected, false, "no", nil, false); err != nil {
		t.Fatal(err)
	}
	wakesBefore := waker.calls

	ids := []string{mine, theirs, asks, rejected, "apr_01K2GY7A2B3C4D5E6F7GHJKMNP"}
	want := map[string]string{
		mine: service.BatchApproved, theirs: service.BatchNotPermitted, asks: service.BatchNeedsInput,
		rejected: service.BatchAlreadyDecided, "apr_01K2GY7A2B3C4D5E6F7GHJKMNP": service.BatchNotFound,
	}
	for round := range 2 {
		items, err := approvals.ApproveAll(ctx, orgID, "test", me, ids, "all fine")
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != len(ids) {
			t.Fatalf("items = %+v", items)
		}
		for _, item := range items {
			if item.Outcome != want[item.ApprovalID] {
				t.Errorf("round %d: %s = %s (%s), want %s", round, item.ApprovalID, item.Outcome, item.Message, want[item.ApprovalID])
			}
		}
	}
	// The second round replayed the first: one wake for the one approval.
	if waker.calls != wakesBefore+1 {
		t.Fatalf("wakes = %d, want %d", waker.calls, wakesBefore+1)
	}
	if _, err := approvals.ApproveAll(ctx, orgID, "test", me, nil, ""); err == nil {
		t.Fatal("an empty batch was accepted")
	}
}
