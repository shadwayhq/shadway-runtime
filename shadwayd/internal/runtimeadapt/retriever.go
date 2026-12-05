package runtimeadapt

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/ledger"
	"github.com/shadwayhq/shadway-runtime/retrieval"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/epistemic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Retriever is the runtime's agent.Retriever: it turns one resolver-issued
// search or fetch into a call on the retrieval service, which evaluates the
// gateway, resolves the credential just-in-time, runs the adapter under the
// delegated principal, stores any fetched object, and returns the ledger record.
//
// It is a thin translation seam. The signed mandate and its source bindings
// travel on the task; this adapter only resolves the task's tenant scope (the
// mandate document does not carry org/mode) and shapes the retrieval.Call. A
// gateway denial is not an error at this port: the retrieval service returns it
// as ErrDenied with a populated, Allowed-false record, and the resolver expects
// that on the result so it can ledger the refusal and mark the need
// unsatisfiable this wake. Only an infrastructure failure returns an error.
//
// Every attempt — allowed or denied — is also written to the retrieval_requests
// operator-audit table before the result is returned. That table is the
// queryable operator view of what a mandate retrieved and what was refused; the
// hash-chained ledger is the tamper-evident record. Both are populated here so
// neither is a claim without an emission.
type Retriever struct {
	ret      *retrieval.Retriever
	db       *storage.Store
	excerpts epistemic.Excerpter
	now      func() time.Time
}

var _ agent.Retriever = (*Retriever)(nil)

// NewRetriever binds the port to the retrieval service, the store it resolves
// tenant scope from and writes the operator-audit row to, and the artifact store
// it reads a fetched object's text back from for the synthesizer. excerpts may
// be nil, in which case a fetched artifact carries no excerpt into this wake's
// staging. now stamps the audit row; a nil clock defaults to time.Now.
func NewRetriever(ret *retrieval.Retriever, db *storage.Store, excerpts epistemic.Excerpter, now func() time.Time) *Retriever {
	if now == nil {
		now = time.Now
	}
	return &Retriever{ret: ret, db: db, excerpts: excerpts, now: now}
}

// Search implements agent.Retriever. It runs inside a DBOS step.
func (r *Retriever) Search(ctx context.Context, req agent.RetrievalSearch) (agent.RetrievalSearchResult, error) {
	call, err := r.callFor(ctx, req.Task, req.Instance, req.OperationID, req.Budget)
	if err != nil {
		return agent.RetrievalSearchResult{}, err
	}
	res, rec, rerr := r.ret.Search(ctx, call, req.Request)
	if err := r.writeAudit(ctx, call, "search", rec); err != nil {
		return agent.RetrievalSearchResult{}, err
	}
	if errors.Is(rerr, retrieval.ErrDenied) {
		// A denial is a recorded outcome, not a failure: hand back the refusal
		// record so the resolver ledgers it and marks the need unsatisfiable.
		return agent.RetrievalSearchResult{Record: rec}, nil
	}
	if rerr != nil {
		return agent.RetrievalSearchResult{}, fmt.Errorf("runtimeadapt: retrieval search %s: %w", req.Instance.ID, rerr)
	}
	return agent.RetrievalSearchResult{Candidates: res.Candidates, Record: rec}, nil
}

// Fetch implements agent.Retriever. It runs inside a DBOS step.
func (r *Retriever) Fetch(ctx context.Context, req agent.RetrievalFetch) (agent.RetrievalFetchResult, error) {
	call, err := r.callFor(ctx, req.Task, req.Instance, req.OperationID, req.Budget)
	if err != nil {
		return agent.RetrievalFetchResult{}, err
	}
	art, rec, rerr := r.ret.Fetch(ctx, call, req.Ref, req.Options)
	if err := r.writeAudit(ctx, call, "fetch", rec); err != nil {
		return agent.RetrievalFetchResult{}, err
	}
	if errors.Is(rerr, retrieval.ErrDenied) {
		return agent.RetrievalFetchResult{Record: rec}, nil
	}
	if rerr != nil {
		return agent.RetrievalFetchResult{}, fmt.Errorf("runtimeadapt: retrieval fetch %s: %w", req.Instance.ID, rerr)
	}

	// The fetched bytes live in the artifact store; only a bounded excerpt of the
	// extracted text rides into this wake's staging for the synthesizer to read.
	// Cite the whole document — the synthesizer proposes a precise span, and the
	// writer resolves the real locator when it records the evidence.
	locator := artifact.Locator{ArtifactID: art.ID, WholeDocument: true}
	var text string
	if r.excerpts != nil {
		text, err = r.excerpts.Excerpt(ctx, call.Scope, locator, epistemic.MaxExcerptBytes)
		if err != nil {
			return agent.RetrievalFetchResult{}, fmt.Errorf("runtimeadapt: excerpt fetched artifact %s: %w", art.ID, err)
		}
	}
	return agent.RetrievalFetchResult{ArtifactID: art.ID, Locator: locator, Text: text, Record: rec}, nil
}

// callFor assembles the retrieval.Call for one retrieval. The signed authority
// and source bindings travel on the task; only the tenant scope is resolved from
// the store, because the mandate document carries no org/mode.
func (r *Retriever) callFor(ctx context.Context, task agent.Task, inst source.Instance, opID string, budget retrieval.RetrievalState) (retrieval.Call, error) {
	tm, err := r.db.LoadMandateForTask(ctx, task.ID)
	if err != nil {
		return retrieval.Call{}, fmt.Errorf("runtimeadapt: load mandate scope for task %s: %w", task.ID, err)
	}
	return retrieval.Call{
		Mandate:     task.Mandate,
		Bindings:    task.SourceGrants,
		Instance:    inst,
		Scope:       artifact.Scope{OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID},
		TaskID:      task.ID,
		OperationID: opID,
		Budget:      budget,
	}, nil
}

// writeAudit records one retrieval attempt in the operator-audit table. It
// mirrors the ledger record's content — hashes, counts, and cost, never titles
// or snippets — keyed uniquely on (task, operation) so a DBOS step replay is a
// harmless no-op. A failed write is surfaced, not swallowed: a broken audit is a
// real fault, and the point of writing it here is that the audit is never a
// claim the code does not honor.
func (r *Retriever) writeAudit(ctx context.Context, call retrieval.Call, kind string, rec ledger.Retrieval) error {
	digest := rec.QueryDigest
	if digest == "" {
		digest = rec.RefHash
	}
	err := r.db.InsertRetrievalRequest(ctx, storage.RetrievalRequest{
		ID:               ids.Derived("rtq", call.OperationID, 0),
		OrgID:            call.Scope.OrgID,
		Mode:             call.Scope.Mode,
		TaskID:           call.TaskID,
		OperationID:      call.OperationID,
		SourceInstanceID: call.Instance.ID,
		Kind:             kind,
		Allowed:          rec.Allowed,
		Reason:           rec.Reason,
		RequestDigest:    digest,
		CandidateCount:   rec.CandidateCount,
		ArtifactID:       rec.ArtifactID,
		CostNanoUSD:      rec.CostNanoUSD,
		Error:            rec.Error,
		CreatedAt:        r.now(),
	})
	if err != nil {
		return fmt.Errorf("runtimeadapt: audit retrieval %s: %w", call.OperationID, err)
	}
	return nil
}
