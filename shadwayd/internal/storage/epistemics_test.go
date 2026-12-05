package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/epistemic"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// TestEpistemicsRoundTrip proves the read model persists and reads back issues,
// needs, and assertions, that an upsert advances mutable fields without losing
// created_at, and that a repeated upsert is idempotent (one row, not two).
func TestEpistemicsRoundTrip(t *testing.T) {
	s := testStore(t)
	orgID, mandateID := seedMandate(t, s)
	taskID := ids.New("tsk")
	seedTask(t, s, orgID, mandateID, taskID, 1)
	ctx := context.Background()
	created := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)

	issueID := ids.New("iss")
	iss := agent.Issue{ID: issueID, Question: "Do I owe the money?", Class: agent.ClaimAccountState, State: agent.IssueOpen}
	if err := s.UpsertIssue(ctx, orgID, "test", mandateID, taskID, iss, created); err != nil {
		t.Fatalf("upsert issue: %v", err)
	}

	got, err := s.GetIssue(ctx, issueID, orgID, "test")
	if err != nil {
		t.Fatalf("get issue: %v", err)
	}
	if got.Question != iss.Question || got.State != agent.IssueOpen || !got.CreatedAt.Equal(created) {
		t.Fatalf("issue round-trip wrong: %+v", got)
	}

	// Advancing the state must move it and keep created_at.
	iss.State = agent.IssueAnswered
	if err := s.UpsertIssue(ctx, orgID, "test", mandateID, taskID, iss, created.Add(time.Hour)); err != nil {
		t.Fatalf("upsert issue again: %v", err)
	}
	got, err = s.GetIssue(ctx, issueID, orgID, "test")
	if err != nil {
		t.Fatalf("get issue again: %v", err)
	}
	if got.State != agent.IssueAnswered || !got.CreatedAt.Equal(created) {
		t.Fatalf("upsert did not advance state or dropped created_at: %+v", got)
	}

	issues, err := s.ListTaskIssues(ctx, taskID, orgID, "test", 60)
	if err != nil {
		t.Fatalf("list issues: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("upsert was not idempotent: %d issue rows", len(issues))
	}

	needID := ids.New("ned")
	need := agent.InformationNeed{
		ID: needID, Question: "Find the withdrawal policy", IssueID: issueID,
		RequiredClasses: []epistemic.SourceClass{epistemic.SourceInstitutionPolicy},
		Disconfirming:   true, Status: agent.NeedOpen,
	}
	if err := s.UpsertInformationNeed(ctx, orgID, "test", mandateID, taskID, need, created); err != nil {
		t.Fatalf("upsert need: %v", err)
	}
	needs, err := s.ListTaskInformationNeeds(ctx, taskID, orgID, "test", 60)
	if err != nil {
		t.Fatalf("list needs: %v", err)
	}
	if len(needs) != 1 || !needs[0].Disconfirming || needs[0].Status != agent.NeedOpen {
		t.Fatalf("need round-trip wrong: %+v", needs)
	}

	asrID := ids.New("asr")
	a := agent.Assertion{
		ID: asrID, Statement: "No repayment clause", Class: agent.ClaimContractualTerm,
		Kind: agent.AssertedByModel, Status: agent.StatusEstablished,
		Supports: []string{"evd_x"}, IssueID: issueID,
		Security:  shadway.SecurityLabel{Confidentiality: shadway.ConfidentialityRestricted, Readers: []string{"finaid@example.edu"}},
		CreatedAt: created,
	}
	if err := s.UpsertAssertion(ctx, orgID, "test", mandateID, taskID, a); err != nil {
		t.Fatalf("upsert assertion: %v", err)
	}
	gotA, err := s.GetAssertion(ctx, asrID, orgID, "test")
	if err != nil {
		t.Fatalf("get assertion: %v", err)
	}
	if gotA.Status != agent.StatusEstablished || gotA.Class != agent.ClaimContractualTerm {
		t.Fatalf("assertion round-trip wrong: %+v", gotA)
	}
	if gotA.Security.Confidentiality != shadway.ConfidentialityRestricted || len(gotA.Security.Readers) != 1 {
		t.Fatalf("assertion security label not persisted: %+v", gotA.Security)
	}
}
