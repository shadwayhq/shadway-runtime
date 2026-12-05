package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestMandateFamilyGrantsKeepActionsSeparate(t *testing.T) {
	ctx := context.Background()
	svc, _, sig, store, org, actor, agent := mandateFixture(t, fakeModels{ok: true})
	if err := service.SyncManagedCapabilities(ctx, store, org, "test", []service.ManagedCapabilitySpec{{Vocabulary: managedVocab(), Activate: []string{"email.send", "email.get_delivery"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateCapability(ctx, storage.NewCapability{
		OrgID: org, Mode: "test", Name: "email.custom", Description: "custom action",
		Risk: "none", Effect: "read", InputSchema: []byte(`{}`), OutputSchema: []byte(`{}`),
		Authorize: []byte(`{}`), Verify: "none", Idempotency: "native", SchemaHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Metadata: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCapabilityExecutionMode(ctx, org, "test", "email.custom", "available"); err != nil {
		t.Fatal(err)
	}
	family := []string{"email"}
	if _, err := store.UpdateAgent(ctx, agent, org, "test", storage.AgentPatch{Capabilities: &family}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		grants *[]string
		count  int
	}{
		{"inherit", nil, 2}, {"narrow", &[]string{"email.send"}, 1}, {"deduplicate", &[]string{"email", "email.send"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := svc.CreateMandate(ctx, org, "test", actor, service.NewMandate{AgentID: agent, Objective: "test grants", Authority: gen.Authority{Capabilities: tc.grants}})
			if err != nil {
				t.Fatal(err)
			}
			if len(m.CapabilityRevisionIDs) != tc.count {
				t.Fatalf("pins = %v", m.CapabilityRevisionIDs)
			}
			tools, err := store.TaskCapabilityTools(ctx, m.ID)
			if err != nil || len(tools) != tc.count {
				t.Fatalf("tools = %v, error = %v", tools, err)
			}
			signed, err := storageLoad(t, ctx, sig, org, m.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(signed.Capabilities) != 1 || signed.Capabilities[0] != "email" || len(signed.Allow) != tc.count {
				t.Fatalf("namespaces=%v actions=%v", signed.Capabilities, signed.Allow)
			}
			for _, r := range signed.Allow {
				if r.Action != "email.send" && r.Action != "email.get_delivery" {
					t.Fatalf("unexpected action %s", r.Action)
				}
			}
		})
	}
	// Neither inactive built-ins nor custom actions inherit family authority.
	var denied *service.CapabilityNotGrantedError
	for _, name := range []string{"email.draft", "email.custom"} {
		_, err := svc.CreateMandate(ctx, org, "test", actor, service.NewMandate{AgentID: agent, Objective: "test", Authority: gen.Authority{Capabilities: &[]string{name}}})
		if !errors.As(err, &denied) {
			t.Fatalf("unauthorized action %s: %v", name, err)
		}
	}
	// A family request intersects action-level possession, including amendments.
	for _, actions := range [][]string{{"email.send"}, {"email.send", "email.get_delivery"}} {
		if _, err := store.UpdateAgent(ctx, agent, org, "test", storage.AgentPatch{Capabilities: &actions}); err != nil {
			t.Fatal(err)
		}
		m, err := svc.CreateMandate(ctx, org, "test", actor, service.NewMandate{AgentID: agent, Objective: "test", Authority: gen.Authority{Capabilities: &family}})
		if err != nil {
			t.Fatal(err)
		}
		signed, err := storageLoad(t, ctx, sig, org, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(signed.Allow) != len(actions) {
			t.Fatalf("family widened action grants: %v", signed.Allow)
		}
		if len(actions) == 1 && signed.Allow[0].Action != "email.send" {
			t.Fatalf("unexpected tool: %v", signed.Allow)
		}
		if _, err := svc.CreateMandateAmendment(ctx, org, "test", actor, m.ID, service.NewMandateAmendment{Authority: gen.Authority{Capabilities: &family}, Reason: "retain held email actions", ExpectedVersion: 1}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := svc.CreateMandate(ctx, org, "test", actor, service.NewMandate{AgentID: agent, Objective: "test", Authority: gen.Authority{Capabilities: &[]string{"phone"}}})
	if !errors.As(err, &denied) {
		t.Fatalf("unheld family: %v", err)
	}
	// Family lookup must remain tenant- and mode-scoped.
	for _, scope := range []struct{ org, mode string }{{org, "live"}, {"another-org", "test"}} {
		_, err := service.ResolveCapabilityGrant(ctx, store, scope.org, scope.mode, "email")
		var unknown *service.CapabilityUnknownError
		if !errors.As(err, &unknown) {
			t.Fatalf("cross-scope resolution: %v", err)
		}
	}
}

// Both entry points must run deployment/billing diagnostics before committing
// authority; keeping this in the resolver also covers amendments.
type rejectingCapabilityChecker struct{ err error }

func (c rejectingCapabilityChecker) CheckCapabilityGrant(context.Context, string, string, string) error {
	return c.err
}

func TestMandateCapabilityCheckerAppliesToCreateAndAmendment(t *testing.T) {
	ctx := context.Background()
	svc, _, sig, store, org, actor, agent := mandateFixture(t, fakeModels{ok: true})
	m, err := svc.CreateMandate(ctx, org, "test", actor, service.NewMandate{AgentID: agent, Objective: "test"})
	if err != nil {
		t.Fatal(err)
	}
	want := &service.CapabilityAvailabilityError{Name: "email.send", Reason: service.CapabilityNotEnabled}
	gated := service.NewMandates(store, sig, fakeModels{ok: true}, &fakeStarter{}, fixedClock{}, nil, nil, rejectingCapabilityChecker{err: want})
	_, err = gated.CreateMandate(ctx, org, "test", actor, service.NewMandate{AgentID: agent, Objective: "test"})
	if !errors.Is(err, want) {
		t.Fatalf("create bypassed availability: %v", err)
	}
	_, err = gated.CreateMandateAmendment(ctx, org, "test", actor, m.ID, service.NewMandateAmendment{Reason: "test", ExpectedVersion: 1})
	if !errors.Is(err, want) {
		t.Fatalf("amendment bypassed availability: %v", err)
	}
}
