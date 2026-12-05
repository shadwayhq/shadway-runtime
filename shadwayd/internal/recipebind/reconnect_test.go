package recipebind

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/drive"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google/googletest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// signedOutConnections reports the app as needing reconnecting while out is
// set, the way the real resolver does for a connection whose sign-in failed.
type signedOutConnections struct {
	googleConnections
	out *atomic.Bool
}

func (c signedOutConnections) Open(ctx context.Context, req ConnectionRequest) (recipe.Connection, error) {
	if c.out.Load() {
		return recipe.Connection{}, recipe.Errorf(recipe.CodeNeedsReconnect, "%s needs reconnecting.", req.ConnectorID)
	}
	return c.googleConnections.Open(ctx, req)
}

// TestASignedOutAppPausesTheFiringUntilReconnected runs drive.upload while
// Drive's sign-in has stopped working: the firing pauses with nothing sent and
// the operation waits on Drive. Reconnecting Drive resumes it, and the upload
// goes through once.
func TestASignedOutAppPausesTheFiringUntilReconnected(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	g := googletest.New(t)
	opts := google.Options{APIBaseURL: g.URL, Effects: connections.StoreEffects(store)}
	reg, err := connectors.NewRegistry([]connectors.Connector{drive.New(opts)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := AppTools(reg)
	if err != nil {
		t.Fatal(err)
	}
	upload := tools["drive.upload"]

	h, taskID := newHarness(t, "actions.run", recipe.Graph{Nodes: []recipe.Node{{ID: "inputs", Type: recipe.NodeInputs}}})
	c, err := store.InsertConnection(ctx, storage.NewConnection{
		OrgID: h.orgID, Mode: "test", ConnectorID: drive.ID, AuthKind: string(connectors.AuthOAuth2), DisplayName: "Drive",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out atomic.Bool
	out.Store(true)
	h.apps = Connectors(reg)
	h.conns = signedOutConnections{googleConnections: googleConnections{g: g, ids: map[string]string{drive.ID: c.ID}}, out: &out}
	h.rebuild()

	res, err := PlaceGraph(ctx, store, shadway.Execution{
		Action: shadway.Action{Name: "actions.run"}, IdempotencyKey: "exec:" + taskID + ":0:0",
		Authority: shadway.Authority{MaxSpendMinor: harnessSpendCap},
	}, taskID, "drive.upload", upload.Description, upload.Graph,
		map[string]any{"name": "MSA - Acme.pdf", "parent_id": "fold-1", "content_text": "signed"}, "actions.run")
	if err != nil || !res.OK {
		t.Fatalf("place = %+v, %v", res, err)
	}
	opID := res.Operation.ID
	if err := h.drive(ctx, opID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpPaused {
		t.Fatalf("status = %s (%s), want paused", op.Status, op.ProgressSummary)
	}
	if g.Effects() != 0 {
		t.Fatal("something reached Drive while it was signed out")
	}
	waits, err := store.AppWaits(ctx, h.orgID, "test")
	if err != nil || len(waits) != 1 || waits[0].ConnectorID != drive.ID || waits[0].Kind != storage.AppWaitReconnect {
		t.Fatalf("waits = %+v, %v", waits, err)
	}

	// Someone reconnects Drive.
	out.Store(false)
	if err := store.MarkConnectionFailed(ctx, c.ID, time.Now(), "signed out"); err != nil {
		t.Fatal(err)
	}
	if err := store.ActivateConnection(ctx, storage.ActivateConnection{OrgID: h.orgID, Mode: "test", ID: c.ID, EncryptedCredentials: []byte("sealed credentials for the fake Drive")}); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpRunning {
		t.Fatalf("after reconnecting, status = %s", op.Status)
	}
	if waits, _ := store.AppWaits(ctx, h.orgID, "test"); len(waits) != 0 {
		t.Fatalf("waits left = %+v", waits)
	}
	if err := h.drive(ctx, opID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s)", op.Status, op.ProgressSummary)
	}
	if g.Effects() != 1 {
		t.Fatalf("Drive saw %d changes, want 1", g.Effects())
	}
}
