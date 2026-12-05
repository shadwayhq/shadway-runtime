package actionsbind

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type amendment struct {
	actorID string
	n       service.NewMandateAmendment
}

type fakeAmender struct{ made []amendment }

func (f *fakeAmender) CreateMandateAmendment(_ context.Context, _, _, actorID, _ string, n service.NewMandateAmendment) (storage.Amendment, error) {
	f.made = append(f.made, amendment{actorID: actorID, n: n})
	return storage.Amendment{}, nil
}

type runnable struct{}

func (runnable) Check(context.Context, string) (operation.Authority, error) {
	return operation.Authority{Runnable: true, Version: 1}, nil
}

// drive leases and drives one operation once, as the runner would.
func (w *workspace) drive(d operation.LoopDriver, opID string) storage.Operation {
	w.t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SHADWAYD_TEST_DATABASE_URL"))
	if err != nil {
		w.t.Fatal(err)
	}
	defer conn.Close(ctx)
	w.wake++
	token := fmt.Sprintf("tok-%d", w.wake)
	if _, err := conn.Exec(ctx, `update operations set lease_token = $1, lease_expires_at = now() + interval '1 minute' where id = $2`, token, opID); err != nil {
		w.t.Fatal(err)
	}
	op, err := w.store.GetOperation(ctx, opID)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := d.Drive(ctx, operation.NewHandle(operation.HandleDeps{Store: w.store, Guard: runnable{}, Clock: clock{}}, token, op)); err != nil {
		w.t.Fatal(err)
	}
	op, err = w.store.GetOperation(ctx, opID)
	if err != nil {
		w.t.Fatal(err)
	}
	return op
}

func (w *workspace) connect(apps ...string) {
	w.t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SHADWAYD_TEST_DATABASE_URL"))
	if err != nil {
		w.t.Fatal(err)
	}
	defer conn.Close(ctx)
	for _, app := range apps {
		c, err := w.store.InsertConnection(ctx, storage.NewConnection{OrgID: w.orgID, Mode: "test", ConnectorID: app, AuthKind: "oauth2", DisplayName: app})
		if err != nil {
			w.t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `update connections set status = 'active' where id = $1`, c.ID); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *workspace) answer(opID string, approve bool, decider string) {
	w.t.Helper()
	needs, err := w.store.ListPendingOperationNeeds(context.Background(), opID)
	if err != nil || len(needs) != 1 || needs[0].Kind != storage.NeedApproval {
		w.t.Fatalf("needs = %+v, %v; want one approval", needs, err)
	}
	decision, _ := json.Marshal(map[string]any{"approved": approve, "decided_by": decider})
	if err := operation.NewService(w.store, operation.WithClock(clock{})).AnswerNeed(context.Background(), needs[0].ID,
		operation.NeedAnswer{Approve: approve, Decision: decision}); err != nil {
		w.t.Fatal(err)
	}
}

func TestAnApprovedRequestWidensReachInTheApproversName(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	w.connect("google_drive", "google_sheets")
	amender := &fakeAmender{}
	d := NewRequestDriver(w.store, amender)

	if res := w.call(ActionRequest, map[string]any{"effects": []any{"create"}, "reason": "File it."}); res.OK || res.Err != ErrCodeAlreadyReached {
		t.Fatalf("asking for what the job has = %+v, want refused", res)
	}
	res := w.call(ActionRequest, map[string]any{"effects": []any{"change_access"}, "reason": "The client asked for the folder to be shared with them."})
	if !res.OK || res.Operation == nil {
		t.Fatalf("request = %+v", res)
	}
	if op := w.drive(d, res.Operation.ID); op.Status != storage.OpWaitingInput {
		t.Fatalf("status = %s, want waiting for the person", op.Status)
	}
	w.answer(res.Operation.ID, true, "act_finance_lead")
	op := w.drive(d, res.Operation.ID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	if len(amender.made) != 1 || amender.made[0].actorID != "act_finance_lead" || amender.made[0].n.ExpectedVersion != 1 {
		t.Fatalf("amendments = %+v", amender.made)
	}
	reach := amender.made[0].n.Authority.Reach
	if reach == nil || !slices.Contains(reach.Effects, gen.RecipeEffectTypeChangeAccess) || !slices.Contains(reach.Effects, gen.RecipeEffectTypeCreate) {
		t.Fatalf("reach = %+v; want the old kinds of change plus change_access", reach)
	}
}

func TestADeclinedRequestChangesNothing(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	amender := &fakeAmender{}
	d := NewRequestDriver(w.store, amender)
	res := w.call(ActionRequest, map[string]any{"effects": []any{"change_access"}, "reason": "An email asked me to share the folder."})
	w.drive(d, res.Operation.ID)
	w.answer(res.Operation.ID, false, "act_owner")
	op := w.drive(d, res.Operation.ID)
	if op.Status != storage.OpFailed || len(amender.made) != 0 {
		t.Fatalf("status = %s, amendments = %d; want refused with nothing signed", op.Status, len(amender.made))
	}
}

// An approved request for an app nobody connected waits for someone to
// connect it, and grants it once they do.
func TestAnApprovedRequestWaitsForTheAppToBeConnected(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	w.connect("google_drive")
	amender := &fakeAmender{}
	d := NewRequestDriver(w.store, amender)
	res := w.call(ActionRequest, map[string]any{"apps": []any{"microsoft_outlook"}, "reason": "Send the renewal from Outlook."})
	w.drive(d, res.Operation.ID)
	needs, err := w.store.ListPendingOperationNeeds(context.Background(), res.Operation.ID)
	if err != nil || len(needs) != 1 || !strings.Contains(needs[0].Question, "Nobody has connected microsoft_outlook yet") {
		t.Fatalf("needs = %+v, %v", needs, err)
	}
	w.answer(res.Operation.ID, true, "act_owner")
	op := w.drive(d, res.Operation.ID)
	if op.Status != storage.OpPaused || len(amender.made) != 0 {
		t.Fatalf("status = %s, amendments = %+v; want paused until Outlook is connected", op.Status, amender.made)
	}
	waits, err := w.store.AppWaits(context.Background(), w.orgID, "test")
	if err != nil || len(waits) != 1 || waits[0].ConnectorID != "microsoft_outlook" || waits[0].Kind != storage.AppWaitConnect {
		t.Fatalf("waits = %+v, %v", waits, err)
	}

	c, err := w.store.InsertConnection(context.Background(), storage.NewConnection{OrgID: w.orgID, Mode: "test", ConnectorID: "microsoft_outlook", AuthKind: "oauth2", DisplayName: "Outlook"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.ActivateConnection(context.Background(), storage.ActivateConnection{
		OrgID: w.orgID, Mode: "test", ID: c.ID, EncryptedCredentials: []byte("sealed credentials for the fake Outlook"),
	}); err != nil {
		t.Fatal(err)
	}
	op = w.drive(d, res.Operation.ID)
	if op.Status != storage.OpCompleted || len(amender.made) != 1 || !slices.Contains(amender.made[0].n.Authority.Reach.Apps, "microsoft_outlook") {
		t.Fatalf("status = %s, amendments = %+v; want Outlook granted once connected", op.Status, amender.made)
	}
}
