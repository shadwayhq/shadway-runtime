package storage

import (
	"context"
	"testing"
)

// TestActionLibraryReadsOriginRunsAndChanges publishes an action a job made,
// changes it on a person's request, runs it twice from the job, and reads
// back what the Actions page shows.
func TestActionLibraryReadsOriginRunsAndChanges(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandateFor(t, s)
	if _, err := s.pool.Exec(ctx, `update mandates set metadata = '{"title":"Schedule final interviews"}' where id = $1`, mandateID); err != nil {
		t.Fatal(err)
	}
	var actorID string
	if err := s.pool.QueryRow(ctx, `select created_by from mandates where id = $1`, mandateID).Scan(&actorID); err != nil {
		t.Fatal(err)
	}

	made := graphRevision(orgID, "test", "scheduling.book_interview", hashA)
	made.Kind, made.Title, made.Summary = "action", "Book an interview", "Finds a time and sends the invite."
	made.Request, made.Reason, made.MandateID = "book interviews", "Omar didn't answer email.", mandateID
	first, err := s.PublishGraphRevision(ctx, made)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	capID := first.Capability.ID
	changed := graphRevision(orgID, "test", "scheduling.book_interview", hashB)
	changed.CapabilityID, changed.ExpectedRevision = capID, 1
	changed.Kind, changed.Title, changed.Summary = "action", "Book an interview", "Sends from talent@acme.com."
	changed.Request, changed.CreatedBy = "Send from talent@acme.com", actorID
	if _, err := s.PublishGraphRevision(ctx, changed); err != nil {
		t.Fatalf("publish change: %v", err)
	}
	// An automation is not an action, so the library leaves it out.
	if _, err := s.PublishGraphRevision(ctx, graphRevision(orgID, "test", "purchasing.file_orders", hashA)); err != nil {
		t.Fatal(err)
	}

	for i, status := range []string{"completed", "failed"} {
		op, _, err := s.PlaceRecipeFiring(ctx, NewOperation{
			ExecutionKey: "exec:" + mandateID + ":" + status, OrgID: orgID, Mode: "test",
			MandateID: mandateID, Kind: "recipe.run", RunMode: RunModeLoop, MaxOpenPerMandate: 8,
			RequestHash: status,
		}, NewRecipeFiring{CapabilityID: capID, CapabilityRevisionID: first.Revision.ID, CapabilityName: "scheduling.book_interview", Inputs: []byte(`{}`)})
		if err != nil {
			t.Fatalf("place firing %d: %v", i, err)
		}
		if _, err := s.pool.Exec(ctx, `update operations set status = $2 where id = $1`, op.ID, status); err != nil {
			t.Fatal(err)
		}
	}

	actions, err := s.ListWorkspaceActions(ctx, orgID, "test", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(actions) != 1 {
		t.Fatalf("actions = %+v, want only the action", actions)
	}
	a := actions[0]
	if a.ID != capID || a.Revision != 2 || a.Title != "Book an interview" {
		t.Errorf("action = %+v", a)
	}
	if a.MadeByMandate != mandateID || a.MadeByJob != "Schedule final interviews" || a.MadeReason != "Omar didn't answer email." {
		t.Errorf("made by = %q %q %q", a.MadeByMandate, a.MadeByJob, a.MadeReason)
	}

	runs, err := s.ActionRunStats(ctx, orgID, "test", "")
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	r := runs[capID]
	if r.Count != 2 || r.Succeeded != 1 || r.Failed != 1 || r.LastMandate != mandateID || r.LastJob != "Schedule final interviews" {
		t.Errorf("runs = %+v", r)
	}

	used, err := s.ActionRunsByJob(ctx, capID, orgID, "test", 10)
	if err != nil {
		t.Fatalf("used in: %v", err)
	}
	if len(used) != 1 || used[0].MandateID != mandateID || used[0].Runs != 2 || used[0].Job != "Schedule final interviews" {
		t.Errorf("used in = %+v", used)
	}

	changes, err := s.ListActionChanges(ctx, capID, orgID, "test", 10)
	if err != nil {
		t.Fatalf("changes: %v", err)
	}
	if len(changes) != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	if c := changes[0]; c.Revision != 2 || c.Request != "Send from talent@acme.com" || c.CreatedBy != actorID || c.CreatedByName == "" || c.MandateID != "" {
		t.Errorf("newest change = %+v", c)
	}
	if c := changes[1]; c.Revision != 1 || c.MandateID != mandateID || c.Job != "Schedule final interviews" || c.Summary != "Finds a time and sends the invite." {
		t.Errorf("first change = %+v", c)
	}
}
