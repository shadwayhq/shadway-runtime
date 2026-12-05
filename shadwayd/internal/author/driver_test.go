package author

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// drive leases and drives one operation once, as the runner would.
func (e *env) drive(d operation.LoopDriver, opID string) storage.Operation {
	e.t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SHADWAYD_TEST_DATABASE_URL"))
	if err != nil {
		e.t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `update operations set lease_token = 'tok', lease_expires_at = now() + interval '1 minute' where id = $1`, opID); err != nil {
		e.t.Fatal(err)
	}
	op, err := e.store.GetOperation(ctx, opID)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := d.Drive(ctx, operation.NewHandle(operation.HandleDeps{Store: e.store, Clock: clock{}}, "tok", op)); err != nil {
		e.t.Fatal(err)
	}
	if op, err = e.store.GetOperation(ctx, opID); err != nil {
		e.t.Fatal(err)
	}
	return op
}

func TestAPersonChangesAnActionAndUndoesIt(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	made := e.make(e.author(&script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}, nil), "register contracts")
	capID := made.Revision.Capability.ID

	if _, err := e.recipes.RequestChange(ctx, e.orgID, "test", e.actorID, capID, "  "); err == nil {
		t.Fatal("an empty change was accepted")
	}
	change, err := e.recipes.RequestChange(ctx, e.orgID, "test", e.actorID, capID, "Use the Public sheet.")
	if err != nil {
		t.Fatal(err)
	}
	s := &script{replies: []modeldriver.Completion{
		reply(toolPropose, map[string]any{
			"name": "legal.register_contract", "description": "Add a signed contract to the public register.",
			"graph": register(true, `"Public"`), "summary": "Contracts now go to the Public sheet.",
		}),
	}}
	if op := e.drive(NewChangeDriver(e.author(s, nil)), change.Operation.ID); op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	got, err := e.recipes.Change(ctx, e.orgID, "test", capID, change.Operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision == nil || got.Revision.Revision != 2 || got.Summary != "Contracts now go to the Public sheet." {
		t.Fatalf("change = %+v, want revision 2 with the summary", got)
	}
	if v := got.Revision; v.ContractVersion != 1 || v.ImplementationVersion != 2 || v.CreatedBy != e.actorID {
		t.Fatalf("revision %d.%d by %s, want 1.2 by the person who asked", v.ContractVersion, v.ImplementationVersion, v.CreatedBy)
	}
	// The change didn't rename the action, so it keeps its title, and it
	// records what the person asked.
	if v := got.Revision; v.Title != "Register a contract" || v.Request != "Use the Public sheet." || v.Summary != "Contracts now go to the Public sheet." {
		t.Fatalf("revision origin = %q / %q / %q", v.Title, v.Request, v.Summary)
	}

	// Undo publishes the first revision again: the same contract, a new
	// implementation.
	undone, err := e.recipes.Restore(ctx, e.orgID, "test", e.actorID, capID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if r := undone.Revision; r.Revision != 3 || r.ContractVersion != 1 || r.ImplementationVersion != 3 ||
		r.GraphHash != made.Revision.Revision.GraphHash {
		t.Fatalf("restored revision %d at %d.%d, want revision 3 at 1.3 with the first graph", r.Revision, r.ContractVersion, r.ImplementationVersion)
	}
	if r := undone.Revision; r.Summary != "Went back to version 1." || r.Title != "Register a contract" {
		t.Fatalf("restored origin = %q / %q", r.Summary, r.Title)
	}
	if _, err := e.recipes.Change(ctx, e.orgID, "test", "cap_other", change.Operation.ID); err == nil {
		t.Fatal("a change was read through another action")
	}
}

func TestAChangeTheChecksRefuseChangesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	made := e.make(e.author(&script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}, nil), "register contracts")
	change, err := e.recipes.RequestChange(ctx, e.orgID, "test", e.actorID, made.Revision.Capability.ID, "Stop checking the row.")
	if err != nil {
		t.Fatal(err)
	}
	var unverified []modeldriver.Completion
	for range maxRounds {
		unverified = append(unverified, propose("legal.register_contract", "Add a contract to the register.", register(false, `"Register"`)))
	}
	op := e.drive(NewChangeDriver(e.author(&script{replies: unverified}, nil)), change.Operation.ID)
	if op.Status != storage.OpFailed || op.ErrorCode != string(recipe.CodeRejected) {
		t.Fatalf("status = %s (%s), want refused", op.Status, op.ErrorCode)
	}
	c, err := e.store.GetCapability(ctx, made.Revision.Capability.ID, e.orgID, "test")
	if err != nil || c.CurrentRevision != 1 {
		t.Fatalf("current revision = %d, %v; want unchanged", c.CurrentRevision, err)
	}
}

func TestAPersonMakesANewAction(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.recipes.RequestMake(ctx, e.orgID, "test", e.actorID, ""); err == nil {
		t.Fatal("an empty request was accepted")
	}
	req, err := e.recipes.RequestMake(ctx, e.orgID, "test", e.actorID, "Add each signed contract to the register.")
	if err != nil {
		t.Fatal(err)
	}
	s := &script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}
	if op := e.drive(NewChangeDriver(e.author(s, nil)), req.Operation.ID); op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	got, err := e.recipes.Make(ctx, e.orgID, "test", req.Operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CapabilityID == "" || got.Revision == nil || got.Revision.Revision != 1 {
		t.Fatalf("make = %+v, want the new action's first revision", got)
	}
	if v := got.Revision; v.Title != "Register a contract" || v.Request != "Add each signed contract to the register." || v.CreatedBy != e.actorID || v.MandateID != "" {
		t.Fatalf("revision origin = %+v", v)
	}

	page, err := e.recipes.Actions(ctx, e.orgID, "test", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	actions := page.Actions
	if len(actions) != 1 || actions[0].Action.ID != got.CapabilityID || actions[0].Title != "Register a contract" || actions[0].Group != "Legal" {
		t.Fatalf("actions = %+v", actions)
	}
	if actions[0].Action.MadeByMandate != "" {
		t.Fatalf("a person's action reads as made by job %q", actions[0].Action.MadeByMandate)
	}
	// A make is not a change of the action it made.
	if _, err := e.recipes.Change(ctx, e.orgID, "test", got.CapabilityID, req.Operation.ID); err == nil {
		t.Fatal("a make was read as a change")
	}
}

// A person's change made as an edit: only the changed step is written, and
// the judge is not asked again when nothing the action promises changed.
func TestAChangeMadeAsAnEdit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	made := e.make(e.author(&script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}, nil), "register contracts")
	capID := made.Revision.Capability.ID

	change, err := e.recipes.RequestChange(ctx, e.orgID, "test", e.actorID, capID, "Use the Public sheet.")
	if err != nil {
		t.Fatal(err)
	}
	step := register(true, `"Public"`)["nodes"].([]map[string]any)[1]
	s := &script{replies: []modeldriver.Completion{
		reply(toolEdit, map[string]any{"steps": []any{step}, "summary": "Contracts now go to the Public sheet."}),
	}}
	j := &judge{}
	if op := e.drive(NewChangeDriver(e.author(s, j)), change.Operation.ID); op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	got, err := e.recipes.Change(ctx, e.orgID, "test", capID, change.Operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision == nil || got.Revision.Revision != 2 || !strings.Contains(string(got.Revision.Graph), "Public") {
		t.Fatalf("change = %+v, want revision 2 on the Public sheet", got)
	}
	if v := got.Revision; v.Title != "Register a contract" || v.Description != "Add a signed contract to the contracts register." {
		t.Fatalf("the edit kept title %q and description %q", v.Title, v.Description)
	}
	if j.calls != 0 {
		t.Fatalf("judge asked %d times for a change that promises nothing new", j.calls)
	}
	if req := s.reqs[0]; req.ReasoningEffort != "none" || req.Tools[0].Name != toolEdit {
		t.Fatalf("change asked with effort %q and tools %v", req.ReasoningEffort, req.Tools[0].Name)
	}
}

// Asking for a change starts its work at once.
func TestAChangeWakesTheRunner(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	made := e.make(e.author(&script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}, nil), "register contracts")
	woke := 0
	recipes := service.NewRecipes(e.store, clock{}, service.WithRecipeRuntime(), service.WithRecipeWake(func() { woke++ }))
	if _, err := recipes.RequestChange(ctx, e.orgID, "test", e.actorID, made.Revision.Capability.ID, "Use the Public sheet."); err != nil {
		t.Fatal(err)
	}
	if _, err := recipes.RequestMake(ctx, e.orgID, "test", e.actorID, "File invoices."); err != nil {
		t.Fatal(err)
	}
	if woke != 2 {
		t.Fatalf("woke the runner %d times, want once per request", woke)
	}
}
