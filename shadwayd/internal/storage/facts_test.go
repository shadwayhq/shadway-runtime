package storage

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// seedMandateFor creates one mandate and returns its id, for tests that attach
// runtime-written rows (facts) to a real mandate.
func seedMandateFor(t *testing.T, s *Store) (orgID, mandateID string) {
	t.Helper()
	sig := testSigner(t)
	ctx := context.Background()
	org, actorID, agentID, agentRevID := seedAgentFor(t, s)
	id := ids.New("mnd")
	signed, _ := shadway.Mandate{ID: id, Version: 1, TaskID: id, ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}.Sign(sig)
	doc, _ := json.Marshal(signed)
	if err := s.CreateMandate(ctx, NewMandate{
		MandateID: id, OrgID: org, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
		Objective: "x", CreatedBy: actorID, Authority: []byte(`{}`), SignedDocument: doc,
		Created: outbox.Event{OrgID: org, Mode: "test", MandateID: id, Type: outbox.TypeMandateCreated,
			Data: json.RawMessage(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: "c:" + id},
	}); err != nil {
		t.Fatal(err)
	}
	return org, id
}

// insertFact writes a fact directly. Facts are runtime-written, so there is no
// public create path; the test seeds the row the read model projects.
func insertFact(t *testing.T, s *Store, orgID, mandateID, key, status string, supersededBy *string) string {
	t.Helper()
	id := ids.New("fct")
	_, err := s.pool.Exec(context.Background(),
		`insert into facts (id, org_id, mode, mandate_id, key, value, status, source_kind, source_ref, observed_at, superseded_by)
		 values ($1, $2, 'test', $3, $4, $5, $6, 'evidence', 'evd_ref', now(), $7)`,
		id, orgID, mandateID, key, []byte(`{"n":1}`), status, supersededBy)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestListMandateFactsReturnsOnlyCurrent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandateFor(t, s)

	current1 := insertFact(t, s, orgID, mandateID, "best_offer", "verified", nil)
	current2 := insertFact(t, s, orgID, mandateID, "delivery", "observed", nil)
	// A superseded fact is history and must not appear in the truth table.
	insertFact(t, s, orgID, mandateID, "best_offer", "asserted", &current1)

	facts, err := s.ListMandateFacts(ctx, orgID, "test", mandateID, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("listed %d current facts, want 2", len(facts))
	}
	got := map[string]bool{facts[0].ID: true, facts[1].ID: true}
	if !got[current1] || !got[current2] {
		t.Errorf("current facts = %v, want %s and %s", got, current1, current2)
	}

	one, err := s.GetFact(ctx, current2, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if one.Key != "delivery" || one.Status != "observed" {
		t.Errorf("GetFact = %+v, want key=delivery status=observed", one)
	}

	if _, err := s.GetFact(ctx, ids.New("fct"), orgID, "test"); err == nil {
		t.Error("GetFact of unknown id returned no error, want ErrNotFound")
	}
}
