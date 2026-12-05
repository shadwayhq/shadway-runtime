package actionsbind

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/author"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeMaker publishes a fixed action, or gives up.
type fakeMaker struct {
	w       *workspace
	name    string
	effects []recipe.EffectType
	apps    []string
	got     []author.Request
}

func (f *fakeMaker) Author(ctx context.Context, r author.Request) (author.Result, error) {
	f.got = append(f.got, r)
	if f.name == "" {
		return author.Result{Reason: "Renaming one file is not a reusable task."}, nil
	}
	f.w.publish(f.name, "Made for the job.", f.effects, f.apps)
	cands, err := f.w.store.ActionCandidates(ctx, f.w.orgID, "test", "", 0)
	if err != nil {
		return author.Result{}, err
	}
	for _, c := range cands {
		if c.Name == f.name {
			return author.Result{
				Published: true, Name: c.Name, Summary: "Submits an invoice.",
				Revision: storage.PublishedRevision{Capability: storage.Capability{ID: c.Revision.CapabilityID, Name: c.Name}, Revision: c.Revision},
			}, nil
		}
	}
	return author.Result{}, nil
}

func (w *workspace) taskActions() []string {
	w.t.Helper()
	have, err := w.store.TaskActions(context.Background(), w.taskID)
	if err != nil {
		w.t.Fatal(err)
	}
	var names []string
	for _, a := range have {
		names = append(names, a.Name)
	}
	return names
}

func TestAMadeActionWithinReachIsAdded(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	maker := &fakeMaker{w: w, name: "finance.submit_invoice", effects: []recipe.EffectType{recipe.EffectTypeCreate}, apps: []string{"google_sheets"}}
	d := NewMakeDriver(w.store, maker)

	if res := w.call(ActionMake, map[string]any{"task": "submit an invoice"}); res.OK || res.Err != channel.ErrCodeInvalidParams {
		t.Fatalf("make without a reason = %+v, want refused", res)
	}
	res := w.call(ActionMake, map[string]any{"task": "submit an invoice to the register", "why": "Every invoice this month needs it."})
	if !res.OK || res.Operation == nil || res.Operation.Kind != ActionMake {
		t.Fatalf("make = %+v", res)
	}
	op := w.drive(d, res.Operation.ID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	var out made
	if err := json.Unmarshal(op.Outcome, &out); err != nil || !out.Added || out.Action != "finance.submit_invoice" || out.ContractVersion != 1 {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
	if got := w.taskActions(); len(got) != 1 || got[0] != "finance.submit_invoice" {
		t.Fatalf("task actions = %v, want the made action", got)
	}
	// The job's feed says it made the action.
	if got := w.feed(); !slices.Equal(got, []string{"action.made finance.submit_invoice r1"}) {
		t.Fatalf("feed = %v", got)
	}
	m, err := w.store.GetMandate(context.Background(), w.taskID, w.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if r := maker.got[0]; r.ActorID != m.CreatedBy || r.Task != "submit an invoice to the register" || r.Why == "" {
		t.Fatalf("author request = %+v, want the task in the name of the job's starter", r)
	}
}

func TestAMadeActionOutsideReachIsPublishedButNotAdded(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	maker := &fakeMaker{w: w, name: "vendors.chase_invoice", effects: []recipe.EffectType{recipe.EffectTypeSend}, apps: []string{"google_gmail"}}
	res := w.call(ActionMake, map[string]any{"task": "chase an unpaid invoice", "why": "Three are overdue."})
	op := w.drive(NewMakeDriver(w.store, maker), res.Operation.ID)
	if op.Status != storage.OpCompleted || !strings.Contains(op.ProgressSummary, "actions.request") {
		t.Fatalf("status = %s, summary %q; want made and the job told to ask", op.Status, op.ProgressSummary)
	}
	for _, name := range w.taskActions() {
		if name == "vendors.chase_invoice" {
			t.Fatal("an action outside the job's reach was added")
		}
	}
}

func TestNothingMadeFailsWithTheReason(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	res := w.call(ActionMake, map[string]any{"task": "rename contract.pdf", "why": "The client asked."})
	op := w.drive(NewMakeDriver(w.store, &fakeMaker{w: w}), res.Operation.ID)
	if op.Status != storage.OpFailed || op.ErrorCode != string(recipe.CodeRejected) || !strings.Contains(op.ProgressSummary, "not a reusable task") {
		t.Fatalf("status = %s (%s) %q", op.Status, op.ErrorCode, op.ProgressSummary)
	}
}
