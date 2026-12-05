package service_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
)

// limitedMandates rebuilds the fixture's service with workspace limits wired in
// and saves limits for the fixture's org.
func limitedMandates(t *testing.T, l storage.WorkspaceLimits) (*service.Mandates, func(string) (gen.Authority, error), string, string, string) {
	t.Helper()
	_, starter, sig, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	if _, err := store.PutWorkspaceLimits(ctx, orgID, "human", l); err != nil {
		t.Fatal(err)
	}
	limits, err := workspacelimits.New(workspacelimits.Config{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	clock := fixedClock{t: time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)}
	svc := service.NewMandates(store, sig, fakeModels{ok: true}, starter, clock, sourcecatalog.New(store, clock, sourcecatalog.Options{}), limits)
	stored := func(mandateID string) (gen.Authority, error) {
		m, err := store.GetMandate(ctx, mandateID, orgID, "test")
		if err != nil {
			return gen.Authority{}, err
		}
		var a gen.Authority
		err = json.Unmarshal(m.Authority, &a)
		return a, err
	}
	return svc, stored, orgID, actorID, agentID
}

func TestCreateMandateRejectsSpendOverTheWorkspaceCap(t *testing.T) {
	task := int64(5000)
	svc, _, orgID, actorID, agentID := limitedMandates(t, storage.WorkspaceLimits{Currency: "usd", TaskSpendMaximum: &task})
	_, err := svc.CreateMandate(context.Background(), orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "buy the thing",
		Authority: gen.Authority{Spend: &gen.SpendAuthority{Maximum: gen.Money{Amount: 9000, Currency: "usd"}}},
	})
	var limit *workspacelimits.LimitError
	if !asErr(err, &limit) || limit.Param != "authority.spend.maximum" {
		t.Fatalf("err = %v, want a workspace LimitError on authority.spend.maximum", err)
	}
}

func TestCreateMandateAppliesWorkspaceLimits(t *testing.T) {
	actions := int32(25)
	svc, stored, orgID, actorID, agentID := limitedMandates(t, storage.WorkspaceLimits{
		Currency: "usd", TaskActionMaximum: &actions,
	})
	ctx := context.Background()
	maximumActions := 100
	mandate, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "send the reminder",
		Authority: gen.Authority{
			MaximumActions: &maximumActions,
			Spend:          &gen.SpendAuthority{Maximum: gen.Money{Amount: 5000, Currency: "usd"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}
	a, err := stored(mandate.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.MaximumActions == nil || *a.MaximumActions != 25 {
		t.Fatalf("maximum_actions = %v, want 25", a.MaximumActions)
	}
	// What asks first is the workspace's rules, read live; limits add no
	// approvals.
	if a.Spend.ApprovalThreshold != nil || a.Approval != nil {
		t.Fatalf("limits added approvals: %+v %+v", a.Spend.ApprovalThreshold, a.Approval)
	}

	// An amendment is held to the same limits.
	amendment, err := svc.CreateMandateAmendment(ctx, orgID, "test", actorID, mandate.ID, service.NewMandateAmendment{
		Authority: gen.Authority{MaximumActions: &maximumActions}, Reason: "more room", ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("CreateMandateAmendment: %v", err)
	}
	var amended gen.Authority
	if err := json.Unmarshal(amendment.Authority, &amended); err != nil {
		t.Fatal(err)
	}
	if *amended.MaximumActions != 25 {
		t.Fatalf("amended authority = %+v", amended)
	}
}
