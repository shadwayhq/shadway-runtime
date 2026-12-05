package runtimeadapt_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
)

// TestEpistemicsReaderWriterRoundTrip proves Apply commits a wake's staged
// issues, needs, and assertions and that LoadWorkingSet reads them back with
// the working set derived correctly: a resolved issue drops out of the active
// set, a satisfied need drops out of the open set.
func TestEpistemicsReaderWriterRoundTrip(t *testing.T) {
	store, _, taskID := harness(t)
	ctx := context.Background()
	at := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	e := runtimeadapt.NewEpistemics(store, nil, func() time.Time { return at })

	openIssue := ids.New("iss")
	doneIssue := ids.New("iss")
	openNeed := ids.New("ned")
	doneNeed := ids.New("ned")
	asr := ids.New("asr")

	staging := agent.EpistemicStaging{
		Issues: []agent.Issue{
			{ID: openIssue, Question: "Do I owe the money?", State: agent.IssueAwaitingResponse},
			{ID: doneIssue, Question: "Was the award reversed?", State: agent.IssueResolved},
		},
		Needs: []agent.InformationNeed{
			{ID: openNeed, Question: "Find the policy", Status: agent.NeedOpen},
			{ID: doneNeed, Question: "Already found", Status: agent.NeedSatisfied},
		},
		Assertions: []agent.Assertion{
			// The model proposes "established"; with no evidence staged behind it,
			// the writer's restatus must overrule that to "unsupported". The model
			// can never set a status directly.
			{ID: asr, Statement: "No repayment clause", Class: agent.ClaimContractualTerm, Kind: agent.AssertedByModel, Status: agent.StatusEstablished, IssueID: openIssue},
		},
	}

	ws, err := e.Apply(ctx, taskID, staging)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(ws.ActiveIssueIDs) != 1 || ws.ActiveIssueIDs[0] != openIssue {
		t.Fatalf("active issues = %v, want [%s]", ws.ActiveIssueIDs, openIssue)
	}
	if len(ws.OpenNeedIDs) != 1 || ws.OpenNeedIDs[0] != openNeed {
		t.Fatalf("open needs = %v, want [%s]", ws.OpenNeedIDs, openNeed)
	}
	if len(ws.ActiveAssertionIDs) != 1 {
		t.Fatalf("active assertions = %v, want 1", ws.ActiveAssertionIDs)
	}

	ws2, staging2, err := e.LoadWorkingSet(ctx, taskID)
	if err != nil {
		t.Fatalf("load working set: %v", err)
	}
	if len(staging2.Issues) != 2 || len(staging2.Needs) != 2 || len(staging2.Assertions) != 1 {
		t.Fatalf("reloaded staging wrong: %d issues, %d needs, %d assertions",
			len(staging2.Issues), len(staging2.Needs), len(staging2.Assertions))
	}
	if len(ws2.ActiveIssueIDs) != 1 || len(ws2.OpenNeedIDs) != 1 {
		t.Fatalf("reloaded working set wrong: issues %v needs %v", ws2.ActiveIssueIDs, ws2.OpenNeedIDs)
	}
	// The runtime-computed status must survive the round trip: no evidence backs
	// the assertion, so restatus made it unsupported regardless of what the model
	// proposed.
	if staging2.Assertions[0].Status != agent.StatusUnsupported {
		t.Fatalf("assertion status = %q, want unsupported (restatus overrules the model)", staging2.Assertions[0].Status)
	}
}
