package runtimeadapt_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/retrieval"
	"github.com/shadwayhq/shadway-runtime/source"
	"github.com/shadwayhq/shadway-runtime/source/memsource"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
)

// staticResolver hands the same adapter back for any instance. The deny path
// never reaches it, which the allowed path relies on to prove resolution
// happens only after the gateway allows.
type staticResolver struct{ src source.EvidenceSource }

func (r staticResolver) Source(context.Context, source.Instance, string, artifact.Scope) (source.EvidenceSource, error) {
	return r.src, nil
}

// nopSink is an ArtifactSink a search never calls.
type nopSink struct{}

func (nopSink) IngestArtifact(context.Context, artifact.Create, artifact.Pending) (artifact.Artifact, error) {
	return artifact.Artifact{}, nil
}

func newRetrievalService(t *testing.T, src source.EvidenceSource) *retrieval.Retriever {
	t.Helper()
	ret, err := retrieval.New(retrieval.Deps{
		Sources: staticResolver{src: src}, Artifacts: nopSink{},
		Clock:         fixedClock{t: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)},
		NewArtifactID: func(op string) string { return "art_" + op },
	})
	if err != nil {
		t.Fatalf("retrieval.New: %v", err)
	}
	return ret
}

// TestRetrieverDenialIsRecordedNotErrored proves a gateway denial comes back as
// a non-error result carrying the Allowed-false record, so the resolver can
// ledger the refusal and mark its need unsatisfiable — a search against an
// instance the mandate did not grant is denied no_source.
func TestRetrieverDenialIsRecordedNotErrored(t *testing.T) {
	store, orgID := storeWithOrg(t)
	ctx := context.Background()

	// Grant nothing; the searched instance is therefore not on the mandate.
	taskID, mandate := seedMandateGranting(t, store, orgID, nil)
	inst := source.Instance{ID: "src_ungranted_x", OrgID: orgID, Kind: source.KindPublicWeb, Status: source.StatusActive,
		Descriptor: source.Descriptor{Kind: source.KindPublicWeb, Modes: source.Modes{Search: true}}}

	adapter := runtimeadapt.NewRetriever(newRetrievalService(t, memsource.New(inst.Descriptor)), store, nil, nil)
	res, err := adapter.Search(ctx, agent.RetrievalSearch{
		Task: agent.Task{ID: taskID, Mandate: mandate}, Instance: inst, OperationID: taskID + ":search:1",
		Request: source.SearchRequest{Query: "anything"},
	})
	if err != nil {
		t.Fatalf("Search returned an error, want the denial on the record: %v", err)
	}
	if res.Record.Allowed || res.Record.Reason != retrieval.ReasonNoSource {
		t.Fatalf("record = %+v, want allowed=false reason=no_source", res.Record)
	}
	if len(res.Candidates) != 0 {
		t.Fatalf("a denied search must stage no candidates, got %d", len(res.Candidates))
	}
}

// TestRetrieverAllowedSearchReturnsCandidates proves an allowed search runs the
// adapter and hands back its candidates plus the allowed record.
func TestRetrieverAllowedSearchReturnsCandidates(t *testing.T) {
	store, orgID := storeWithOrg(t)
	ctx := context.Background()

	instID := seedInstance(t, store, orgID, "web", source.KindPublicWeb)
	taskID, mandate := seedMandateGranting(t, store, orgID, []shadway.SourceGrant{{SourceInstanceID: instID}})

	desc := source.Descriptor{Kind: source.KindPublicWeb, Modes: source.Modes{Search: true}}
	src := memsource.New(desc, memsource.Object{
		ExternalID: "doc-1", Title: "Withdrawal policy", Text: "the policy text", Kind: artifact.KindWebPage,
	})
	adapter := runtimeadapt.NewRetriever(newRetrievalService(t, src), store, nil, nil)

	instance, err := store.GetSourceInstance(ctx, instID, orgID, "test")
	if err != nil {
		t.Fatalf("get instance: %v", err)
	}
	// A public-web instance carries no credential, but the retriever still
	// requires a binding for it (with an empty credential ref) before it resolves
	// the adapter — the same binding the task loader builds from the mandate.
	task := agent.Task{ID: taskID, Mandate: mandate, SourceGrants: []shadway.SourceBinding{{SourceInstanceID: instID}}}
	res, err := adapter.Search(ctx, agent.RetrievalSearch{
		Task: task, Instance: instance.Instance, OperationID: taskID + ":search:1",
		Request: source.SearchRequest{Query: "withdrawal"},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if !res.Record.Allowed {
		t.Fatalf("record = %+v, want allowed", res.Record)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Ref.ExternalID != "doc-1" {
		t.Fatalf("candidates = %+v, want the one seeded doc", res.Candidates)
	}

	// The operator-audit row is actually written, not merely claimed: the search
	// must be queryable in retrieval_requests as an allowed search of the instance.
	audit, err := store.ListRetrievalRequests(ctx, taskID, orgID, "test")
	if err != nil {
		t.Fatalf("list retrieval requests: %v", err)
	}
	if len(audit) != 1 || audit[0].Kind != "search" || !audit[0].Allowed || audit[0].SourceInstanceID != instID {
		t.Fatalf("audit rows = %+v, want one allowed search of %s", audit, instID)
	}
}
