package service

import (
	"context"
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Evidence is the use-cases behind the read-only evidence endpoints. Evidence
// is written by the runtime as it works, never through the public API, so this
// service only reads.
type Evidence struct {
	store     *storage.Store
	artifacts *artifactstore.Store
}

// NewEvidence builds the evidence use-cases over a store. artifacts is nil
// when no object store is configured; ContentURL then returns
// ErrArtifactsUnavailable and every other read is unaffected.
func NewEvidence(store *storage.Store, artifacts *artifactstore.Store) *Evidence {
	return &Evidence{store: store, artifacts: artifacts}
}

// Evidence reads one evidence record within the caller's organization and mode.
func (s *Evidence) Evidence(ctx context.Context, orgID, mode, id string) (storage.Evidence, error) {
	return s.store.GetEvidence(ctx, id, orgID, mode)
}

// ContentURL mints a short-lived URL for the bytes of the artifact the
// evidence cites.
func (s *Evidence) ContentURL(ctx context.Context, orgID, mode, id string) (string, time.Time, error) {
	if s.artifacts == nil {
		return "", time.Time{}, ErrArtifactsUnavailable
	}
	e, err := s.store.GetEvidence(ctx, id, orgID, mode)
	if err != nil {
		return "", time.Time{}, err
	}
	u, expires, err := s.artifacts.ContentURL(ctx, artifact.Scope{OrgID: orgID, Mode: mode, MandateID: e.MandateID}, e.ArtifactID)
	if errors.Is(err, artifact.ErrNotFound) {
		return "", time.Time{}, storage.ErrNotFound
	}
	return u, expires, err
}

// EvidencePage is one page of evidence plus whether more follow and the resume
// cursor.
type EvidencePage struct {
	Evidence   []storage.Evidence
	HasMore    bool
	NextCursor string
}

// ListMandateEvidence returns a page of one mandate's evidence, newest first.
// An unknown mandate id yields an empty page, not an error — the listing is
// scoped to the caller's tenant, so absence and non-existence are
// indistinguishable by design.
func (s *Evidence) ListMandateEvidence(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (EvidencePage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return EvidencePage{}, err
	}
	rows, err := s.store.ListMandateEvidence(ctx, orgID, mode, mandateID,
		int32(limit+1), afterCreated, afterID)
	if err != nil {
		return EvidencePage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(e storage.Evidence) (time.Time, string) {
		return e.CreatedAt, e.ID
	})
	return EvidencePage{Evidence: page, HasMore: hasMore, NextCursor: next}, nil
}
