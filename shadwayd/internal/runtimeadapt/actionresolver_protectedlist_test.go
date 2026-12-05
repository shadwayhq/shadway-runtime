package runtimeadapt

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// callTool is a capability whose one protected param is a list of aliases bound
// to the phone sink, the shape phone.call declares.
func callTool() *storage.CapabilityTool {
	return &storage.CapabilityTool{
		Name: "phone.call",
		InputSchema: []byte(`{"type":"object","properties":{` +
			`"phone_number":{"type":"string"},` +
			`"protected_aliases":{"type":"array","items":{"type":"string"},"x-protected-list":{"sink":"phone_counterparty"}}}}`),
	}
}

func callAction(aliases ...string) *shadway.Action {
	list := make([]any, 0, len(aliases))
	for _, alias := range aliases {
		list = append(list, alias)
	}
	return &shadway.Action{
		Name:        "phone.call",
		Params:      map[string]any{"phone_number": "+15551234567", "protected_aliases": list},
		ParamLabels: map[string]shadway.SecurityLabel{"phone_number": {}, "protected_aliases": {}},
		Audience:    []string{"+15551234567"},
	}
}

func callProposalTask(action *shadway.Action) (shadway.ProposedAction, agent.Task) {
	return shadway.ProposedAction{Name: "phone.call", Params: action.Params},
		agent.Task{ID: "task-1", Mandate: shadway.Mandate{ID: "m1", Principal: "act_1"}}
}

// The sink, not the capability author, picks the projection: an SSN goes to the
// counterparty as last4 even though its policy also admits full.
func TestResolveProtectedList_SinkNarrowsProjection(t *testing.T) {
	t.Parallel()
	broker := &fakeBroker{
		byAlias:  map[string]ResolvedAlias{"identity_ssn": {ValueID: "prv_1", Kind: protecteddata.KindSSN}},
		decision: DisclosureDecision{Outcome: DisclosureAuthorized, AuthorizationID: "auth_1", Destination: "+15551234567"},
	}
	r := &ActionResolver{broker: broker}
	action := callAction("identity_ssn")
	proposal, task := callProposalTask(action)

	if err := r.resolveProtected(context.Background(), task, action, proposal, callTool()); err != nil {
		t.Fatalf("resolveProtected: %v", err)
	}
	if len(broker.authorized) != 1 {
		t.Fatalf("authorize calls = %d, want 1", len(broker.authorized))
	}
	intent := broker.authorized[0]
	if intent.Sink != protecteddata.SinkPhoneCounterparty || intent.Projection != protecteddata.ProjectionLast4 {
		t.Fatalf("intent sink/projection = %q/%q", intent.Sink, intent.Projection)
	}
	if intent.ValueID != "prv_1" || intent.Destination != "+15551234567" || intent.Field != "protected_aliases.identity_ssn" {
		t.Fatalf("intent = %+v", intent)
	}
	if len(action.ProtectedDisclosures) != 1 || action.ProtectedDisclosures[0].AuthorizationID != "auth_1" {
		t.Fatalf("disclosures = %+v", action.ProtectedDisclosures)
	}
	label := action.ParamLabels["protected_aliases"]
	if label.Confidentiality != shadway.ConfidentialityRestricted {
		t.Fatalf("confidentiality = %q, want restricted", label.Confidentiality)
	}
	if len(label.Readers) != 1 || label.Readers[0] != "+15551234567" {
		t.Fatalf("readers = %v, want the canonical destination only", label.Readers)
	}
}

// A value the sink cannot project at all is blocked before the broker is asked.
// Nothing is authorized for it and nothing is pending: no approval could make a
// recorded call safe to speak a password into.
func TestResolveProtectedList_UnprojectableKindBlocksWithoutAuthorizing(t *testing.T) {
	t.Parallel()
	broker := &fakeBroker{
		byAlias: map[string]ResolvedAlias{
			"account_password": {ValueID: "prv_2", Kind: protecteddata.KindPassword},
			"identity_ssn":     {ValueID: "prv_1", Kind: protecteddata.KindSSN},
		},
		decision: DisclosureDecision{Outcome: DisclosureAuthorized, AuthorizationID: "auth_1", Destination: "+15551234567"},
	}
	r := &ActionResolver{broker: broker}
	action := callAction("account_password", "identity_ssn")
	proposal, task := callProposalTask(action)

	if err := r.resolveProtected(context.Background(), task, action, proposal, callTool()); err != nil {
		t.Fatalf("resolveProtected: %v", err)
	}
	if len(action.BlockedProtectedDisclosures) != 1 {
		t.Fatalf("blocked = %+v, want the password only", action.BlockedProtectedDisclosures)
	}
	blocked := action.BlockedProtectedDisclosures[0]
	if blocked.Alias != "account_password" || blocked.ParamKey != "protected_aliases" ||
		blocked.Sink != protecteddata.SinkPhoneCounterparty {
		t.Fatalf("blocked = %+v", blocked)
	}
	if len(action.PendingProtectedDisclosures) != 0 {
		t.Fatal("a blocked disclosure was routed to approval")
	}
	// The other alias still goes through, and only it was ever put to the broker.
	if len(broker.authorized) != 1 || broker.authorized[0].ValueID != "prv_1" {
		t.Fatalf("authorized intents = %+v", broker.authorized)
	}
	if len(action.ProtectedDisclosures) != 1 || action.ProtectedDisclosures[0].Alias != "identity_ssn" {
		t.Fatalf("disclosures = %+v", action.ProtectedDisclosures)
	}
	if sources := action.ParamLabels["protected_aliases"].Sources; len(sources) != 1 || sources[0].Ref != "identity_ssn" {
		t.Fatalf("sources = %+v, want the disclosed alias only", sources)
	}
}

func TestResolveProtectedList_FailsClosed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		broker ProtectedDisclosureBroker
		mutate func(*shadway.Action)
	}{
		{
			name:   "no broker",
			broker: nil,
		},
		{
			name:   "unknown alias",
			broker: &fakeBroker{byAlias: map[string]ResolvedAlias{}},
		},
		{
			name: "policy denied",
			broker: &fakeBroker{
				byAlias:  map[string]ResolvedAlias{"identity_ssn": {ValueID: "prv_1", Kind: protecteddata.KindSSN}},
				decision: DisclosureDecision{Outcome: DisclosureDenied},
			},
		},
		{
			name: "fan-out audience",
			broker: &fakeBroker{
				byAlias:  map[string]ResolvedAlias{"identity_ssn": {ValueID: "prv_1", Kind: protecteddata.KindSSN}},
				decision: DisclosureDecision{Outcome: DisclosureAuthorized, AuthorizationID: "auth_1", Destination: "+15551234567"},
			},
			mutate: func(a *shadway.Action) { a.Audience = []string{"+15551234567", "+15559999999"} },
		},
		{
			name: "param is not a list of strings",
			broker: &fakeBroker{
				byAlias:  map[string]ResolvedAlias{"identity_ssn": {ValueID: "prv_1", Kind: protecteddata.KindSSN}},
				decision: DisclosureDecision{Outcome: DisclosureAuthorized, AuthorizationID: "auth_1", Destination: "+15551234567"},
			},
			mutate: func(a *shadway.Action) { a.Params["protected_aliases"] = []any{42} },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &ActionResolver{broker: tc.broker}
			action := callAction("identity_ssn")
			if tc.mutate != nil {
				tc.mutate(action)
			}
			proposal, task := callProposalTask(action)
			err := r.resolveProtected(context.Background(), task, action, proposal, callTool())
			var pe *agent.ProposalError
			if !errors.As(err, &pe) || pe.Reason != agent.RejectProtectedDisclosure {
				t.Fatalf("err = %v, want a protected_disclosure rejection", err)
			}
			if len(action.ProtectedDisclosures) != 0 {
				t.Fatal("a rejected disclosure was still recorded")
			}
			if len(action.ParamLabels["protected_aliases"].Readers) != 0 {
				t.Fatal("a rejected param carries readers")
			}
		})
	}
}

// An unknown sink in a stored schema is a wiring error, not a disclosure to
// guess at.
func TestResolveProtectedList_UnknownSinkIsAnError(t *testing.T) {
	t.Parallel()
	tool := &storage.CapabilityTool{
		Name:        "phone.call",
		InputSchema: []byte(`{"type":"object","properties":{"protected_aliases":{"type":"array","x-protected-list":{"sink":"carrier_pigeon"}}}}`),
	}
	r := &ActionResolver{broker: &fakeBroker{}}
	action := callAction("identity_ssn")
	proposal, task := callProposalTask(action)
	if err := r.resolveProtected(context.Background(), task, action, proposal, tool); err == nil {
		t.Fatal("an unknown sink was accepted")
	}
}
