package recipebind

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/drive"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google/googletest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulecheck"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestStarterRuleAsksBeforeSharingOutside runs drive.share the way a job's
// call runs it, sharing with someone Shadway has never contacted. The
// starter rules ask the job owner first (the first-contact rule comes before
// the sharing one): nothing reaches Drive until someone approves, the stop is
// recorded against the rule, and the approval makes the person a known
// contact.
func TestStarterRuleAsksBeforeSharingOutside(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	g := googletest.New(t)
	opts := google.Options{APIBaseURL: g.URL, Effects: connections.StoreEffects(store)}
	reg, err := connectors.NewRegistry([]connectors.Connector{drive.New(opts)}, nil)
	tNoErr(t, err)
	tools, err := AppTools(reg)
	tNoErr(t, err)
	share := tools["drive.share"]

	h, taskID := newHarness(t, "actions.run", recipe.Graph{Nodes: []recipe.Node{{ID: "inputs", Type: recipe.NodeInputs}}})
	c, err := store.InsertConnection(ctx, storage.NewConnection{
		OrgID: h.orgID, Mode: "test", ConnectorID: drive.ID, AuthKind: string(connectors.AuthOAuth2), DisplayName: "Drive",
	})
	tNoErr(t, err)
	h.apps, h.conns = Connectors(reg), googleConnections{g: g, ids: map[string]string{drive.ID: c.ID}}
	h.facts, h.rules = Facts(reg), rulecheck.New(store)
	h.rebuild()

	res, err := PlaceGraph(ctx, store, shadway.Execution{
		Action: shadway.Action{Name: "actions.run"}, IdempotencyKey: "exec:" + taskID + ":0:0",
		Authority: shadway.Authority{MaxSpendMinor: harnessSpendCap},
	}, taskID, "drive.share", share.Description, share.Graph,
		map[string]any{"file_id": "fold-1", "email": "Priya@Lumen.com", "role": "reader"}, "actions.run")
	tNoErr(t, err)
	tOKNow(t, res.OK)
	opID := res.Operation.ID

	tNoErr(t, h.drive(ctx, opID))
	op := h.op(opID)
	tEqNow(t, storage.OpWaitingApproval, op.Status, op.ProgressSummary)
	tZero(t, g.Effects(), "nothing reaches Drive before someone answers")

	firstContact := rules.Starter(h.orgID, "test")[0].ID
	counts, err := store.RuleDecisionCounts(ctx, h.orgID, "test", time.Now().Add(-time.Hour))
	tNoErr(t, err)
	tEq(t, map[string]map[string]int{firstContact: {storage.RuleAsked: 1}}, counts)

	needs, err := store.ListPendingOperationNeeds(ctx, opID)
	tNoErr(t, err)
	tLen(t, needs, 1)
	_, _, err = store.AnswerOperationNeed(ctx, opID, storage.OpFence{Version: &op.StateVersion}, storage.AnswerNeed{
		NeedID: needs[0].ID, Approve: true, At: time.Now(), DecidedBy: "usr_dana",
	})
	tNoErr(t, err)

	tNoErr(t, h.drive(ctx, opID))
	op = h.op(opID)
	tEqNow(t, storage.OpCompleted, op.Status, op.ProgressSummary)
	tEq(t, 1, g.Effects())

	recent, err := store.RecentRuleDecisions(ctx, h.orgID, "test", firstContact, 5)
	tNoErr(t, err)
	tLen(t, recent, 1)
	tEq(t, storage.RuleApproved, recent[0].Resolution)
	tEq(t, "usr_dana", recent[0].DecidedBy)
	known, err := store.KnownContacts(ctx, h.orgID, "test", []string{"priya@lumen.com"})
	tNoErr(t, err)
	tEq(t, []string{"priya@lumen.com"}, known)
}
