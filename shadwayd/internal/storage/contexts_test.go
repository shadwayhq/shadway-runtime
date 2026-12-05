package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"
)

// TestAWakeRecordsEachInspectionRound proves a wake that recompiles after
// inspecting evidence records each prompt as its own row, and that replaying
// a recording is still a no-op.
func TestAWakeRecordsEachInspectionRound(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	seedTask(t, s, orgID, mandateID, mandateID, 1)
	rec := NewContextRecorder(s)
	at := time.Date(2026, 10, 7, 20, 35, 0, 0, time.UTC)
	first := agent.CompiledContext{ID: "context:" + mandateID + ":1", TaskID: mandateID, Wake: 1, At: at}
	round := agent.CompiledContext{ID: "context:" + mandateID + ":1:inspect:0", TaskID: mandateID, Wake: 1, At: at.Add(time.Second)}
	for _, cc := range []agent.CompiledContext{first, round, round} {
		if err := rec.RecordContext(ctx, cc); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ListCompiledContexts(ctx, mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != first.ID || got[1].ID != round.ID {
		t.Fatalf("contexts = %+v, want the first compile then the round", got)
	}
}
