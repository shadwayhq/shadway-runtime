package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func seedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A rule added to a running mandate is a signed amendment the gateway then
// enforces; a stale version is refused like any amendment.
func TestMandateAutonomyRuleIsASignedAmendment(t *testing.T) {
	mandates, _, sig, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandates.UseApprovalDefaults(service.NewApprovalRouting(store))
	autonomy := service.NewAutonomy(store, mandates, fixedClock{t: time.Now()})
	created, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "rules"})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := storageLoad(t, ctx, sig, orgID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	action := signed.Allow[0].Action

	if _, err := autonomy.AddMandateRule(ctx, orgID, "test", actorID, created.ID, gen.AutonomyRuleSpec{Effect: "ask", Action: action}, 7, "stale"); err == nil {
		t.Fatal("a stale version was accepted")
	}
	amendment, err := autonomy.AddMandateRule(ctx, orgID, "test", actorID, created.ID, gen.AutonomyRuleSpec{Effect: "ask", Action: action}, 1, "ask me first")
	if err != nil {
		t.Fatal(err)
	}
	if amendment.Version != 2 {
		t.Fatalf("amendment version = %d", amendment.Version)
	}
	resigned, err := storageLoad(t, ctx, sig, orgID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, asks := resigned.Escalation.AsksFirst(shadway.Action{Name: action}); !asks {
		t.Fatalf("signed escalation = %+v", resigned.Escalation)
	}
	rules, err := autonomy.MandateRules(ctx, orgID, "test", created.ID, 10, "")
	if err != nil || len(rules.Rules) != 1 || rules.Rules[0].Scope != service.ScopeMandate {
		t.Fatalf("mandate rules = %+v, %v", rules, err)
	}
	// Another tenant cannot read them.
	if _, err := autonomy.MandateRules(ctx, ids.New("org"), "test", created.ID, 10, ""); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cross-tenant read = %v", err)
	}
}

// A workspace's rules are read live on every change, never copied into a
// mandate; a caller's own signed rules still get ids.
func TestWorkspaceRulesAreNotCopiedIntoAuthorities(t *testing.T) {
	_, _, _, store, orgID, _, _ := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	routing := service.NewApprovalRouting(store)

	a, err := routing.ApplyApprovalDefaults(ctx, orgID, "test", gen.Authority{})
	if err != nil || (a.Approval != nil && a.Approval.Autonomy != nil) {
		t.Fatalf("copied = %+v, %v", a.Approval, err)
	}
	own := []gen.AutonomyRuleSpec{{Effect: "ask", Action: "email.send"}}
	a, err = routing.ApplyApprovalDefaults(ctx, orgID, "test", gen.Authority{Approval: &gen.ApprovalAuthority{Autonomy: &own}})
	if err != nil || len(*a.Approval.Autonomy) != 1 || (*a.Approval.Autonomy)[0].Id == nil {
		t.Fatalf("own rules = %+v, %v", a.Approval, err)
	}
}

func TestSuggestionsComeFromCleanApprovals(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	pool := seedPool(t)
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	autonomy := service.NewAutonomy(store, mandates, fixedClock{t: now})
	created, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "suggest"})
	if err != nil {
		t.Fatal(err)
	}
	insert := func(capability, to string, amount int, status string) {
		id := ids.New("apr")
		action := `{"capability":"` + capability + `","arguments":{"amount_minor":` + itoa(amount) + `},"consequence":"c"}`
		if _, err := pool.Exec(ctx, `insert into approvals (id, org_id, mode, mandate_id, question, action, workflow_id, resume_topic,
			requested_at, expires_at, metadata, notification_key, action_digest, audience, status, updated_at)
			values ($1,$2,'test',$3,'q',$4,$3,$5,$6,$7,'{}',$8,'d',$9,$10,$6)`,
			id, orgID, created.ID, action, "t:"+id, now.Add(-24*time.Hour), now, "n:"+id, []string{to}, status); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		insert("email.send", "ap@vendor.com", 5000, "approved")
	}
	for range 3 {
		insert("email.send", "ops@risky.com", 5000, "approved")
	}
	insert("email.send", "ops@risky.com", 5000, "rejected")
	insert("email.send", "x@other.com", 5000, "approved")

	page, err := autonomy.Suggestions(ctx, orgID, "test", "", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Suggestions) != 1 {
		t.Fatalf("suggestions = %+v", page.Suggestions)
	}
	sug := page.Suggestions[0]
	if sug.Counterparty != "vendor.com" || sug.Approvals != 4 || sug.Rule.Effect != shadway.AutonomyRun ||
		*sug.Rule.MaxAmountMinor != 10000 || sug.Rule.Recipients[0] != shadway.RecipientKnown ||
		!strings.Contains(sug.Sentence, "You approved 4 like this for vendor.com") {
		t.Fatalf("suggestion = %+v", sug)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// "This should have asked me" files an eval case without the action's
// arguments, offers an ask rule, and signs it when asked to.
func TestFeedbackTightensAndFilesAnEvalCase(t *testing.T) {
	mandates, _, sig, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	pool := seedPool(t)
	mandates.UseApprovalDefaults(service.NewApprovalRouting(store))
	autonomy := service.NewAutonomy(store, mandates, fixedClock{t: time.Now()})
	created, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "feedback"})
	if err != nil {
		t.Fatal(err)
	}
	signed, _ := storageLoad(t, ctx, sig, orgID, created.ID)
	action := signed.Allow[0].Action
	eventID := ids.New("evt")
	data, _ := json.Marshal(gen.CapabilityExecutionEventData{Execution: gen.CapabilityExecution{
		Id: "exe_01K2H0EA2B3C4D5E6F7GHJKMNP", Capability: action, Status: "completed", StartedAt: time.Now(),
	}})
	if _, err := pool.Exec(ctx, `insert into events (id, org_id, mode, mandate_id, sequence, type, data, occurred_at, dedupe_key)
		values ($1,$2,'test',$3,1000,'capability.execution_completed',$4,now(),$5)`, eventID, orgID, created.ID, data, "x:"+eventID); err != nil {
		t.Fatal(err)
	}

	if _, err := autonomy.Feedback(ctx, orgID, "test", actorID, service.FeedbackRequest{MandateID: created.ID, EventID: eventID, Apply: true}); err == nil {
		t.Fatal("apply without expected_version was accepted")
	}
	result, err := autonomy.Feedback(ctx, orgID, "test", actorID, service.FeedbackRequest{
		MandateID: created.ID, EventID: eventID, Note: "Ask me next time.", Apply: true, ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Amendment == nil || result.Feedback.Action != action || result.Preview.Widens {
		t.Fatalf("feedback = %+v", result)
	}
	resigned, err := storageLoad(t, ctx, sig, orgID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rule, asks := resigned.Escalation.AsksFirst(shadway.Action{Name: action}); !asks || rule.ID != result.Feedback.Rule.ID {
		t.Fatalf("signed ask rule = %+v, %v (feedback rule %s)", rule, asks, result.Feedback.Rule.ID)
	}

	var kase []byte
	if err := pool.QueryRow(ctx, `select kase from autonomy_eval_cases where feedback_id = $1`, result.Feedback.ID).Scan(&kase); err != nil {
		t.Fatal(err)
	}
	var evalCase map[string]any
	if err := json.Unmarshal(kase, &evalCase); err != nil || evalCase["expected"] != "ask" || evalCase["action"] != action ||
		evalCase["version"].(float64) != 1 || evalCase["note"] != "Ask me next time." {
		t.Fatalf("eval case = %s", kase)
	}
	if strings.Contains(string(kase), "arguments") {
		t.Fatalf("eval case carries arguments: %s", kase)
	}

	// Saying it again returns the same feedback and signs nothing new.
	again, err := autonomy.Feedback(ctx, orgID, "test", actorID, service.FeedbackRequest{
		MandateID: created.ID, EventID: eventID, Apply: true, ExpectedVersion: 2,
	})
	if err != nil || again.Feedback.ID != result.Feedback.ID || again.Amendment != nil {
		t.Fatalf("replay = %+v, %v", again, err)
	}

	// Feedback needs an action that ran, on this mandate.
	var domainErr *ontology.Error
	if _, err := autonomy.Feedback(ctx, orgID, "test", actorID, service.FeedbackRequest{MandateID: created.ID, EventID: ids.New("evt")}); !errors.As(err, &domainErr) || domainErr.Param != "event" {
		t.Fatalf("missing event = %v", err)
	}
}
