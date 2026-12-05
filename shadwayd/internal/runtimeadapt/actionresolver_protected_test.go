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

// fakeBroker is a scripted disclosure broker: it returns a fixed alias resolution
// and authorization decision, so the resolver's protected pass can be exercised
// without the protected store.
type fakeBroker struct {
	resolved     ResolvedAlias
	resolveOK    bool
	resolveErr   error
	decision     DisclosureDecision
	authorizeErr error
	authorized   []protecteddata.DisclosureIntent
	// byAlias, when set, resolves each alias separately, for a param that carries
	// several aliases of different kinds.
	byAlias map[string]ResolvedAlias
}

func (f *fakeBroker) ResolveAlias(_ context.Context, _, alias string) (ResolvedAlias, bool, error) {
	if f.byAlias != nil {
		resolved, ok := f.byAlias[alias]
		return resolved, ok, f.resolveErr
	}
	return f.resolved, f.resolveOK, f.resolveErr
}

func (f *fakeBroker) Authorize(_ context.Context, intent protecteddata.DisclosureIntent, _ string) (DisclosureDecision, error) {
	f.authorized = append(f.authorized, intent)
	return f.decision, f.authorizeErr
}

// ssnTool is a capability whose one param is a protected SSN, disclosed full.
func ssnTool() *storage.CapabilityTool {
	return &storage.CapabilityTool{
		Name:        "verify.identity",
		InputSchema: []byte(`{"type":"object","properties":{"ssn":{"type":"string","x-protected":{"kind":"ssn","projection":"full"}},"to":{"type":"string"}}}`),
	}
}

func ssnAction() *shadway.Action {
	return &shadway.Action{
		Name:        "verify.identity",
		Params:      map[string]any{"ssn": "identity_ssn", "to": "buyer@example.com"},
		ParamLabels: map[string]shadway.SecurityLabel{"ssn": {}, "to": {}},
		Audience:    []string{"buyer@example.com"},
	}
}

func ssnProposalTask() (shadway.ProposedAction, agent.Task) {
	return shadway.ProposedAction{Name: "verify.identity", Params: map[string]any{"ssn": "identity_ssn", "to": "buyer@example.com"}},
		agent.Task{ID: "task-1", Mandate: shadway.Mandate{ID: "m1", Principal: "act_1"}}
}

func TestResolveProtected_AuthorizedStampsPolicyReadersAndRecords(t *testing.T) {
	t.Parallel()
	broker := &fakeBroker{
		resolved:  ResolvedAlias{ValueID: "prv_1", Kind: protecteddata.KindSSN},
		resolveOK: true,
		decision:  DisclosureDecision{Outcome: DisclosureAuthorized, AuthorizationID: "auth_1", Destination: "buyer@example.com"},
	}
	r := &ActionResolver{broker: broker}
	action := ssnAction()
	proposal, task := ssnProposalTask()

	if err := r.resolveProtected(context.Background(), task, action, proposal, ssnTool()); err != nil {
		t.Fatalf("resolveProtected: %v", err)
	}

	// The intent the broker saw is an api_field disclosure of the resolved value to
	// the proposed destination, with the declared projection.
	if len(broker.authorized) != 1 {
		t.Fatalf("authorize calls = %d, want 1", len(broker.authorized))
	}
	intent := broker.authorized[0]
	if intent.ValueID != "prv_1" || intent.Sink != protecteddata.SinkAPIField ||
		intent.Destination != "buyer@example.com" || intent.Field != "ssn" ||
		intent.Projection != protecteddata.ProjectionFull || intent.ParentOperationID != intent.ChildOperationID {
		t.Fatalf("intent = %+v", intent)
	}

	// The label is stamped entirely from policy: restricted, with the broker's
	// canonical destination as the sole reader and the alias as a profile source.
	label := action.ParamLabels["ssn"]
	if label.Confidentiality != shadway.ConfidentialityRestricted {
		t.Fatalf("confidentiality = %q, want restricted", label.Confidentiality)
	}
	if len(label.Readers) != 1 || label.Readers[0] != "buyer@example.com" {
		t.Fatalf("readers = %v, want the canonical destination only", label.Readers)
	}
	if len(label.Sources) != 1 || label.Sources[0].Kind != shadway.ProvenanceProfile || label.Sources[0].Ref != "identity_ssn" {
		t.Fatalf("sources = %+v, want a single profile ref to the alias", label.Sources)
	}

	// The disclosure is recorded for the executor to materialize; the param keeps
	// the alias, never the value.
	if len(action.ProtectedDisclosures) != 1 {
		t.Fatalf("disclosures = %d, want 1", len(action.ProtectedDisclosures))
	}
	d := action.ProtectedDisclosures[0]
	if d.ParamKey != "ssn" || d.Alias != "identity_ssn" || d.AuthorizationID != "auth_1" {
		t.Fatalf("disclosure = %+v", d)
	}
	if action.Params["ssn"] != "identity_ssn" {
		t.Fatal("the param no longer holds the alias")
	}
}

func TestResolveProtected_NeedsApprovalRecordsPendingIntent(t *testing.T) {
	t.Parallel()
	broker := &fakeBroker{
		resolved: ResolvedAlias{ValueID: "prv_1", Kind: protecteddata.KindSSN}, resolveOK: true,
		decision: DisclosureDecision{Outcome: DisclosureNeedsApproval, Destination: "buyer@example.com"},
	}
	r := &ActionResolver{broker: broker}
	action := ssnAction()
	proposal, task := ssnProposalTask()

	if err := r.resolveProtected(context.Background(), task, action, proposal, ssnTool()); err != nil {
		t.Fatalf("resolveProtected: %v", err)
	}
	if len(action.ProtectedDisclosures) != 0 || len(action.PendingProtectedDisclosures) != 1 {
		t.Fatalf("authorized = %+v, pending = %+v", action.ProtectedDisclosures, action.PendingProtectedDisclosures)
	}
	pending := action.PendingProtectedDisclosures[0]
	if pending.ParamKey != "ssn" || pending.Alias != "identity_ssn" ||
		pending.Intent.ValueID != "prv_1" || pending.Intent.Destination != "buyer@example.com" {
		t.Fatalf("pending = %+v", pending)
	}
	if readers := action.ParamLabels["ssn"].Readers; len(readers) != 1 || readers[0] != "buyer@example.com" {
		t.Fatalf("pending readers = %v", readers)
	}
}

func TestResolveProtected_FailsClosed(t *testing.T) {
	t.Parallel()
	authorized := DisclosureDecision{Outcome: DisclosureAuthorized, AuthorizationID: "auth_1", Destination: "buyer@example.com"}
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
			broker: &fakeBroker{resolveOK: false, decision: authorized},
		},
		{
			name:   "kind mismatch",
			broker: &fakeBroker{resolved: ResolvedAlias{ValueID: "prv_1", Kind: protecteddata.KindGovID}, resolveOK: true, decision: authorized},
		},
		{
			name:   "policy denied",
			broker: &fakeBroker{resolved: ResolvedAlias{ValueID: "prv_1", Kind: protecteddata.KindSSN}, resolveOK: true, decision: DisclosureDecision{Outcome: DisclosureDenied}},
		},
		{
			// More than one recipient has no single canonical destination to authorize.
			name:   "fan-out audience",
			broker: &fakeBroker{resolved: ResolvedAlias{ValueID: "prv_1", Kind: protecteddata.KindSSN}, resolveOK: true, decision: authorized},
			mutate: func(a *shadway.Action) { a.Audience = []string{"a@example.com", "b@example.com"} },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &ActionResolver{broker: tc.broker}
			action := ssnAction()
			if tc.mutate != nil {
				tc.mutate(action)
			}
			proposal, task := ssnProposalTask()
			err := r.resolveProtected(context.Background(), task, action, proposal, ssnTool())
			var pe *agent.ProposalError
			if !errors.As(err, &pe) || pe.Reason != agent.RejectProtectedDisclosure {
				t.Fatalf("err = %v, want a protected_disclosure rejection", err)
			}
			if len(action.ProtectedDisclosures) != 0 {
				t.Fatal("a rejected disclosure was still recorded")
			}
			// A failed authorization never stamps a reader set that could be mistaken
			// for a granted one.
			if len(action.ParamLabels["ssn"].Readers) != 0 {
				t.Fatalf("rejected param carries readers %v", action.ParamLabels["ssn"].Readers)
			}
		})
	}
}

// A tool with no protected params leaves an ordinary action untouched.
func TestResolveProtected_NoProtectedParamsIsNoop(t *testing.T) {
	t.Parallel()
	r := &ActionResolver{broker: &fakeBroker{}}
	action := &shadway.Action{Name: "email.send", Params: map[string]any{"to": "x@example.com"}, ParamLabels: map[string]shadway.SecurityLabel{}}
	proposal := shadway.ProposedAction{Name: "email.send", Params: action.Params}
	tool := &storage.CapabilityTool{Name: "email.send", InputSchema: []byte(`{"type":"object","properties":{"to":{"type":"string"}}}`)}
	if err := r.resolveProtected(context.Background(), agent.Task{ID: "t"}, action, proposal, tool); err != nil {
		t.Fatalf("resolveProtected: %v", err)
	}
	if len(action.ProtectedDisclosures) != 0 {
		t.Fatal("a non-protected action recorded a disclosure")
	}
}
