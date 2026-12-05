package runtimeadapt

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/epistemic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// maxInspectBytes bounds the text one inspected span pulls into the prompt. It
// is larger than a citation excerpt — inspection is the planner reading a clause
// or a figure in context, not a headline — but still bounded so a plan cannot
// pull an unbounded body into the model's window.
const maxInspectBytes = 8192

// EvidenceInspector is the runtime's agent.EvidenceReader: it resolves a plan's
// inspect_evidence request to excerpts of the underlying artifact text, scoped
// to the task's own mandate. An evidence id or artifact from another mandate
// resolves to nothing — inspection can never read across the case boundary.
type EvidenceInspector struct {
	db       *storage.Store
	excerpts epistemic.Excerpter
}

var _ agent.EvidenceReader = (*EvidenceInspector)(nil)

// NewEvidenceInspector binds the reader to a store and the artifact-store
// excerpter it reads representation text through. A nil excerpter yields empty
// text (the record still resolves, but there is nothing to read).
func NewEvidenceInspector(db *storage.Store, excerpts epistemic.Excerpter) *EvidenceInspector {
	return &EvidenceInspector{db: db, excerpts: excerpts}
}

// Excerpt implements agent.EvidenceReader. It resolves the request's one
// addressing form — a bounded list of evidence ids, or an artifact id with a
// locator — to excerpts. A request that resolves nothing (all ids out of the
// mandate, an artifact that is not the task's) returns an empty slice, never an
// error: an inspection that finds nothing is a fact for the planner, not a
// failed run.
func (r *EvidenceInspector) Excerpt(ctx context.Context, taskID string, req agent.InspectRequest) ([]agent.Excerpt, error) {
	if !req.Valid() {
		return nil, nil
	}
	tm, err := r.db.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	scope := artifact.Scope{OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID}

	if req.ArtifactID != "" {
		loc := req.Locator
		if loc.ArtifactID == "" {
			loc.ArtifactID = req.ArtifactID
		}
		// GetArtifactInMandate scopes the artifact to this task's mandate, so an
		// artifact id from another case resolves to nothing rather than its text.
		if _, err := r.db.GetArtifactInMandate(ctx, req.ArtifactID, scope.OrgID, scope.Mode, scope.MandateID); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil, nil
			}
			return nil, fmt.Errorf("runtimeadapt: inspect artifact %s: %w", req.ArtifactID, err)
		}
		text, err := r.excerpt(ctx, scope, loc)
		if err != nil {
			return nil, err
		}
		return []agent.Excerpt{{ArtifactID: req.ArtifactID, Locator: loc, Text: text}}, nil
	}

	out := make([]agent.Excerpt, 0, len(req.EvidenceIDs))
	for _, id := range req.EvidenceIDs {
		ev, err := r.db.GetEvidence(ctx, id, scope.OrgID, scope.Mode)
		if errors.Is(err, storage.ErrNotFound) || (err == nil && ev.MandateID != scope.MandateID) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("runtimeadapt: inspect evidence %s: %w", id, err)
		}
		text, err := r.excerpt(ctx, scope, ev.Locator)
		if err != nil {
			return nil, err
		}
		out = append(out, agent.Excerpt{ArtifactID: ev.ArtifactID, Locator: ev.Locator, Text: text})
	}
	return out, nil
}

// excerpt reads bounded text for a locator, tolerating a locator the store
// cannot resolve to a span: an inspection of a whole document with no extracted
// text yields empty text, not an error.
func (r *EvidenceInspector) excerpt(ctx context.Context, scope artifact.Scope, loc artifact.Locator) (string, error) {
	if r.excerpts == nil {
		return "", nil
	}
	text, err := r.excerpts.Excerpt(ctx, scope, loc, maxInspectBytes)
	if err != nil {
		if errors.Is(err, artifact.ErrInvalidLocator) {
			return "", nil
		}
		return "", fmt.Errorf("runtimeadapt: excerpt %s: %w", loc.ArtifactID, err)
	}
	return text, nil
}
