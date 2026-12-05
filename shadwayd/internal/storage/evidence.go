package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Evidence is one located span of an artifact as stored. The 0004 metadata
// columns (Type, Title, ContentType, SizeBytes, SHA256, Source, ContentRef)
// are kept for readers; a writer fills them from the artifact. ContentRef is
// deprecated and MUST NOT appear in any public projection.
type Evidence struct {
	ID          string
	OrgID       string
	Mode        string
	MandateID   string
	Type        string
	Title       string
	ContentType string
	SizeBytes   *int64
	SHA256      *string
	Source      string
	ContentRef  *string
	ProducedBy  string
	CreatedAt   time.Time

	ArtifactID       string
	RepresentationID string
	Locator          artifact.Locator
	Excerpt          string
	Quality          epistemic.Quality
	Classification   artifact.Classification
	TaskID           string
	OperationID      string
	// CreatedBy is who chose the span: resolver, planner, human, or ingress.
	CreatedBy      string
	CounterpartyID string
	OriginGroup    string
}

// CreateEvidence appends one evidence row. Evidence is append-only: the schema
// refuses updates and deletes. A row whose id already exists is left as is,
// so a replayed durable step writes nothing twice. The locator must address
// something; ArtifactID must be set.
func (s *Store) CreateEvidence(ctx context.Context, e Evidence) error {
	if e.ArtifactID == "" {
		return errors.New("storage: evidence needs an artifact id")
	}
	if e.Locator.ArtifactID == "" {
		e.Locator.ArtifactID = e.ArtifactID
	}
	if err := e.Locator.Validate(); err != nil {
		return fmt.Errorf("storage: evidence %s: %w", e.ID, err)
	}
	locator, err := json.Marshal(e.Locator)
	if err != nil {
		return fmt.Errorf("storage: marshal evidence locator: %w", err)
	}
	q := e.Quality
	if q.SourceClass == "" {
		q.SourceClass = epistemic.SourceGeneralWeb
	}
	if q.Authenticity == "" {
		q.Authenticity = epistemic.AuthenticityUnverified
	}
	if q.Directness == "" {
		q.Directness = epistemic.DirectnessPrimary
	}
	classification := e.Classification
	if classification == "" {
		classification = artifact.ClassificationInternal
	}
	createdBy := e.CreatedBy
	if createdBy == "" {
		createdBy = "ingress"
	}
	err = s.q.InsertEvidence(ctx, sqlcgen.InsertEvidenceParams{
		ID: e.ID, OrgID: e.OrgID, Mode: e.Mode, MandateID: e.MandateID,
		Type: e.Type, Title: e.Title, ContentType: e.ContentType,
		SizeBytes: e.SizeBytes, Sha256: e.SHA256, Source: e.Source,
		ContentRef: e.ContentRef, ProducedBy: e.ProducedBy, CreatedAt: e.CreatedAt,
		ArtifactID: e.ArtifactID, RepresentationID: optional(e.RepresentationID), Locator: locator,
		Excerpt: e.Excerpt, SourceClass: string(q.SourceClass), Authenticity: string(q.Authenticity),
		Directness: string(q.Directness), Classification: string(classification),
		TaskID: optional(e.TaskID), OperationID: e.OperationID, CreatedByKind: createdBy,
		CounterpartyID: optional(e.CounterpartyID), OriginGroup: e.OriginGroup,
	})
	if err != nil {
		return fmt.Errorf("storage: insert evidence %s: %w", e.ID, err)
	}
	return nil
}

// GetEvidence reads one evidence record within an organization and mode.
func (s *Store) GetEvidence(ctx context.Context, id, orgID, mode string) (Evidence, error) {
	row, err := s.q.GetEvidence(ctx, sqlcgen.GetEvidenceParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Evidence{}, ErrNotFound
	}
	if err != nil {
		return Evidence{}, fmt.Errorf("storage: get evidence %s: %w", id, err)
	}
	return evidenceFromRow(row)
}

// ListMandateEvidence returns up to limit of one mandate's evidence, newest
// first, resuming strictly after the (afterCreated, afterID) cursor when set.
func (s *Store) ListMandateEvidence(ctx context.Context, orgID, mode, mandateID string, limit int32, afterCreated *time.Time, afterID *string) ([]Evidence, error) {
	rows, err := s.q.ListMandateEvidence(ctx, sqlcgen.ListMandateEvidenceParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID,
		Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list evidence for mandate %s: %w", mandateID, err)
	}
	return evidenceFromRows(rows)
}

// ListArtifactEvidence returns every evidence span on one artifact, oldest
// first.
func (s *Store) ListArtifactEvidence(ctx context.Context, artifactID, orgID, mode string) ([]Evidence, error) {
	rows, err := s.q.ListArtifactEvidence(ctx, sqlcgen.ListArtifactEvidenceParams{ArtifactID: artifactID, OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list evidence for artifact %s: %w", artifactID, err)
	}
	return evidenceFromRows(rows)
}

func evidenceFromRows(rows []sqlcgen.Evidence) ([]Evidence, error) {
	out := make([]Evidence, 0, len(rows))
	for _, row := range rows {
		e, err := evidenceFromRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func evidenceFromRow(row sqlcgen.Evidence) (Evidence, error) {
	var loc artifact.Locator
	if len(row.Locator) != 0 {
		if err := json.Unmarshal(row.Locator, &loc); err != nil {
			return Evidence{}, fmt.Errorf("storage: decode locator of evidence %s: %w", row.ID, err)
		}
	}
	return Evidence{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, MandateID: row.MandateID,
		Type: row.Type, Title: row.Title, ContentType: row.ContentType,
		SizeBytes: row.SizeBytes, SHA256: row.Sha256, Source: row.Source,
		ContentRef: row.ContentRef, ProducedBy: row.ProducedBy, CreatedAt: row.CreatedAt,
		ArtifactID: row.ArtifactID, RepresentationID: deref(row.RepresentationID), Locator: loc,
		Excerpt: row.Excerpt,
		Quality: epistemic.Quality{
			SourceClass:  epistemic.SourceClass(row.SourceClass),
			Authenticity: epistemic.Authenticity(row.Authenticity),
			Directness:   epistemic.Directness(row.Directness),
			Freshness:    epistemic.FreshnessUnknown,
		},
		Classification: artifact.Classification(row.Classification),
		TaskID:         deref(row.TaskID), OperationID: row.OperationID, CreatedBy: row.CreatedByKind,
		CounterpartyID: deref(row.CounterpartyID), OriginGroup: row.OriginGroup,
	}, nil
}
