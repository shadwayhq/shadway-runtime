package agent

import "testing"

func TestSummarizePlanCountsOnlyEstablishedWork(t *testing.T) {
	st := State{Plan: WorkPlan{ActiveID: "wi_3", Items: []WorkItem{
		{ID: "wi_1", Title: "Book Ana", Status: WorkDone, Closure: ClosureConfirmed},
		{ID: "wi_2", Title: "Book Leo", Status: WorkDone, Closure: ClosureUnconfirmed},
		{ID: "wi_3", Title: "Book Priya", Status: WorkActive},
		{ID: "wi_4", Title: "Book Omar", Status: WorkBlocked, BlockedOn: "Gmail needs reconnecting"},
		{ID: "wi_5", Title: "Book Sam", Status: WorkDropped, DropReason: "Withdrew"},
		{ID: "wi_6", Title: "Book Rosa", Status: WorkPending},
	}}}
	s := SummarizePlan(st)
	if s.Total != 5 || s.Done != 1 || s.Blocked != 1 {
		t.Fatalf("total %d done %d blocked %d; want 5, 1, 1 (dropped left out, unconfirmed not done)", s.Total, s.Done, s.Blocked)
	}
	if s.Active != "Book Priya" || s.BlockedReason != "Gmail needs reconnecting" {
		t.Fatalf("active %q blocked %q", s.Active, s.BlockedReason)
	}
	want := []string{"done", "waiting", "active", "blocked", "pending"}
	for i, it := range s.Items {
		if it.Status != want[i] {
			t.Fatalf("item %s status %s, want %s", it.ID, it.Status, want[i])
		}
	}
}

func TestPlanSummaryDigestTracksChanges(t *testing.T) {
	st := State{Plan: WorkPlan{Items: []WorkItem{{ID: "wi_1", Title: "Book Ana", Status: WorkPending}}}}
	before := SummarizePlan(st).Digest
	if again := SummarizePlan(st).Digest; again != before {
		t.Fatal("the same plan gave two digests")
	}
	st.Plan.Items[0].Status = WorkDone
	st.Plan.Items[0].Closure = ClosureConfirmed
	if after := SummarizePlan(st).Digest; after == before {
		t.Fatal("finishing an item did not change the digest")
	}
}
