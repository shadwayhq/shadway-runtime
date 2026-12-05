package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

type wakeRow struct {
	topic, key string
	signal     agent.Signal
}

func decisionWakes(t *testing.T, workflowID string) []wakeRow {
	t.Helper()
	rows, err := dbtest.Pool(t).Query(context.Background(),
		`select topic, idempotency_key, payload from workflow_wakes where workflow_id = $1 order by id`, workflowID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []wakeRow
	for rows.Next() {
		var w wakeRow
		var payload []byte
		if err := rows.Scan(&w.topic, &w.key, &payload); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload, &w.signal); err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	return out
}

// TestAnswerDecisionReachesTheJobOnce walks a question from the job's ask to
// a person's answer: the job's wake carries the chosen option, a second
// answer from another channel changes nothing, and approve/reject refuse it.
func TestAnswerDecisionReachesTheJobOnce(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "schedule the final interviews",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 14, 9, 41, 0, 0, time.UTC)
	ask := shadway.Ask{
		Headline: "Priya can only do Oct 20. Book it?",
		Choices: []shadway.AskChoice{
			{Label: "Offer a remote interview Thursday", Value: "Thu Oct 16", Suggested: true},
			{Label: "Book Oct 20", Warning: "3 days after your deadline"},
		},
	}
	asker := runtimeadapt.NewAsker(store)
	req := agent.AskRequest{
		TaskID: mandate.ID, Key: "ask:" + mandate.ID + ":0:0", Ask: ask,
		RequestedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	id, err := asker.Ask(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := asker.Ask(ctx, req); err != nil || again != id {
		t.Fatalf("replayed ask = %q, %v; want %q", again, err, id)
	}

	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	approvals := service.NewApprovals(store, cipher, fixedClock{t: now.Add(time.Minute)}, new(fakeApprovalWaker), nil, nil)
	decider := service.Decider{ActorID: actorID}

	var domainErr *ontology.Error
	if _, err := approvals.ResolveApproval(ctx, orgID, "test", decider, id, true, "", nil, false); !errors.As(err, &domainErr) {
		t.Fatalf("approve on a question = %v, want a state error", err)
	}
	if _, err := approvals.AnswerDecision(ctx, orgID, "test", decider, id, shadway.AskAnswer{ChoiceID: "9", Channel: "app"}); !errors.As(err, &domainErr) {
		t.Fatalf("unknown choice = %v, want a parameter error", err)
	}

	won, err := approvals.AnswerDecision(ctx, orgID, "test", decider, id, shadway.AskAnswer{ChoiceID: "1", Note: "keep it short", Channel: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if won.Status != "approved" {
		t.Fatalf("status = %q", won.Status)
	}
	late, err := approvals.AnswerDecision(ctx, orgID, "test", decider, id, shadway.AskAnswer{ChoiceID: "2", Channel: "email"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(late.Answer, won.Answer) {
		t.Fatalf("a later answer replaced the first: %s", late.Answer)
	}

	wakes := decisionWakes(t, mandate.ID)
	if len(wakes) != 1 {
		t.Fatalf("wakes = %d, want 1", len(wakes))
	}
	w := wakes[0]
	if w.topic != agent.AwaitTopic(mandate.ID) || w.key != "decision:"+id {
		t.Fatalf("wake = %s %s", w.topic, w.key)
	}
	payload, _ := w.signal.Data["payload"].(map[string]any)
	if w.signal.Data["kind"] != agent.DecisionAnswered || payload["decision"] != id ||
		payload["choice"] != "Offer a remote interview Thursday" || payload["value"] != "Thu Oct 16" || payload["note"] != "keep it short" {
		t.Fatalf("wake signal = %+v", w.signal.Data)
	}

	// The head of the job never moved: it kept working the whole time.
	head, err := store.GetMandate(ctx, mandate.ID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.CurrentApprovalID != nil {
		t.Fatal("a question paused the job")
	}
}

// TestUnansweredDecisionTellsTheJob proves the expiry sweep closes an overdue
// question and wakes the job with an expired outcome.
func TestUnansweredDecisionTellsTheJob(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "renew the contract",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC)
	id, err := runtimeadapt.NewAsker(store).Ask(ctx, agent.AskRequest{
		TaskID: mandate.ID, Key: "ask:" + mandate.ID + ":0:0",
		Ask:         shadway.Ask{Headline: "Renew for one year or two?", Choices: []shadway.AskChoice{{Label: "One year"}, {Label: "Two years"}}},
		RequestedAt: now, ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.DecisionExpirer{Store: store}.ExpireDecisions(ctx, now.Add(2*time.Hour), 10)
	if err != nil || closed < 1 {
		t.Fatalf("closed = %d, %v", closed, err)
	}
	got, err := store.GetApproval(ctx, id, orgID, "test")
	if err != nil || got.Status != "expired" {
		t.Fatalf("decision = %+v, %v", got, err)
	}
	wakes := decisionWakes(t, mandate.ID)
	if len(wakes) != 1 || wakes[0].signal.Data["kind"] != agent.DecisionExpired {
		t.Fatalf("wakes = %+v", wakes)
	}
}
