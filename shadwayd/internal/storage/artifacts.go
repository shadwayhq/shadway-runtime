package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Blob is one stored byte sequence's record. ObjectKey is where the bytes are
// in the object store; it never leaves the service.
type Blob struct {
	ID        string
	OrgID     string
	SHA256    string
	SizeBytes int64
	ObjectKey string
	State     string
	Legacy    bool
	CreatedAt time.Time
}

// UpsertBlob records that the object at objectKey holds the bytes with the
// given hash. If the organization already has a blob for that hash, the
// existing row is returned and the caller's id is unused; the caller then
// deletes the duplicate object it uploaded.
func (s *Store) UpsertBlob(ctx context.Context, b Blob) (Blob, error) {
	row, err := s.q.UpsertBlob(ctx, sqlcgen.UpsertBlobParams{
		ID: b.ID, OrgID: b.OrgID, Sha256: b.SHA256, SizeBytes: b.SizeBytes,
		ObjectKey: b.ObjectKey, CreatedAt: b.CreatedAt,
	})
	if err != nil {
		return Blob{}, fmt.Errorf("storage: upsert blob %s: %w", b.ID, err)
	}
	return blobFromRow(row), nil
}

// GetBlob reads one blob within an organization.
func (s *Store) GetBlob(ctx context.Context, id, orgID string) (Blob, error) {
	row, err := s.q.GetBlob(ctx, sqlcgen.GetBlobParams{ID: id, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Blob{}, ErrNotFound
	}
	if err != nil {
		return Blob{}, fmt.Errorf("storage: get blob %s: %w", id, err)
	}
	return blobFromRow(row), nil
}

// InsertArtifact appends one artifact row. It does nothing when a row with the
// same id or the same dedupe key already exists; the caller reads the row back
// with GetArtifact or FindArtifactByIdentity to learn which one won.
func (s *Store) InsertArtifact(ctx context.Context, a artifact.Artifact, operationID string) error {
	audience, err := json.Marshal(nonNil(a.Source.Security.Audience))
	if err != nil {
		return fmt.Errorf("storage: marshal artifact audience: %w", err)
	}
	err = s.q.InsertArtifact(ctx, sqlcgen.InsertArtifactParams{
		ID: a.ID, OrgID: a.OrgID, Mode: a.Mode, MandateID: a.MandateID, TaskID: optional(a.TaskID),
		Kind: string(a.Kind), MediaType: a.MediaType, Filename: a.Filename, SizeBytes: a.SizeBytes,
		Sha256: a.SHA256, BlobID: optional(a.BlobID),
		SourceInstanceID: a.Source.SourceInstanceID, ExternalID: a.Source.ExternalID, Version: a.Source.Version,
		Uri: a.Source.URI, RetrievedAt: a.Source.RetrievedAt, ParentArtifactID: optional(a.Source.ParentArtifactID),
		Classification: string(a.Source.Security.Classification), Audience: audience,
		AccessedAs: a.Source.Security.AccessedAs, OperationID: operationID, CreatedAt: a.CreatedAt,
	})
	if err != nil {
		return fmt.Errorf("storage: insert artifact %s: %w", a.ID, err)
	}
	return nil
}

// GetArtifact reads one artifact within an organization and mode.
func (s *Store) GetArtifact(ctx context.Context, id, orgID, mode string) (artifact.Artifact, error) {
	row, err := s.q.GetArtifact(ctx, sqlcgen.GetArtifactParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return artifact.Artifact{}, ErrNotFound
	}
	if err != nil {
		return artifact.Artifact{}, fmt.Errorf("storage: get artifact %s: %w", id, err)
	}
	return artifactFromRow(row)
}

// GetArtifactInMandate reads one artifact and requires it to belong to the
// mandate; a match in another mandate of the same tenant is ErrNotFound.
func (s *Store) GetArtifactInMandate(ctx context.Context, id, orgID, mode, mandateID string) (artifact.Artifact, error) {
	row, err := s.q.GetArtifactInMandate(ctx, sqlcgen.GetArtifactInMandateParams{ID: id, OrgID: orgID, Mode: mode, MandateID: mandateID})
	if errors.Is(err, pgx.ErrNoRows) {
		return artifact.Artifact{}, ErrNotFound
	}
	if err != nil {
		return artifact.Artifact{}, fmt.Errorf("storage: get artifact %s: %w", id, err)
	}
	return artifactFromRow(row)
}

// FindArtifactByIdentity resolves an artifact by its dedupe key.
func (s *Store) FindArtifactByIdentity(ctx context.Context, orgID, mode, mandateID, sha256 string, src artifact.Source) (artifact.Artifact, error) {
	row, err := s.q.FindArtifactByIdentity(ctx, sqlcgen.FindArtifactByIdentityParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, Sha256: sha256,
		SourceInstanceID: src.SourceInstanceID, ExternalID: src.ExternalID, Version: src.Version,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return artifact.Artifact{}, ErrNotFound
	}
	if err != nil {
		return artifact.Artifact{}, fmt.Errorf("storage: find artifact by identity: %w", err)
	}
	return artifactFromRow(row)
}

// SearchSourceArtifacts is keyword search over one source instance's ready
// artifacts in a mandate, newest first. A hit matches query in its filename
// or in any extracted text.
func (s *Store) SearchSourceArtifacts(ctx context.Context, orgID, mode, mandateID, sourceInstanceID, query string, limit int32) ([]artifact.Artifact, error) {
	rows, err := s.q.SearchSourceArtifacts(ctx, sqlcgen.SearchSourceArtifactsParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, SourceInstanceID: sourceInstanceID, Query: query, RowLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: search artifacts of %s: %w", sourceInstanceID, err)
	}
	out := make([]artifact.Artifact, 0, len(rows))
	for _, row := range rows {
		a, err := artifactFromRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// ListMandateArtifacts returns up to limit of one mandate's artifacts, newest
// first, resuming strictly after the (afterCreated, afterID) cursor when set.
func (s *Store) ListMandateArtifacts(ctx context.Context, orgID, mode, mandateID string, limit int32, afterCreated *time.Time, afterID *string) ([]artifact.Artifact, error) {
	rows, err := s.q.ListMandateArtifacts(ctx, sqlcgen.ListMandateArtifactsParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list artifacts for mandate %s: %w", mandateID, err)
	}
	out := make([]artifact.Artifact, 0, len(rows))
	for _, row := range rows {
		a, err := artifactFromRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// InsertRepresentation appends one representation row; a duplicate id or
// natural key is ignored.
func (s *Store) InsertRepresentation(ctx context.Context, orgID, mode string, r artifact.Representation, createdAt time.Time) error {
	err := s.q.InsertRepresentation(ctx, sqlcgen.InsertRepresentationParams{
		ID: r.ID, ArtifactID: r.ArtifactID, OrgID: orgID, Mode: mode, Kind: string(r.Kind),
		MediaType: r.MediaType, BlobID: optional(r.BlobID), SizeBytes: r.SizeBytes, Sha256: r.SHA256,
		Processor: r.Processor, Page: pageColumn(r.Page), Text: r.Text, CreatedAt: createdAt,
	})
	if err != nil {
		return fmt.Errorf("storage: insert representation %s: %w", r.ID, err)
	}
	return nil
}

// GetRepresentation reads one representation within an organization and mode.
func (s *Store) GetRepresentation(ctx context.Context, id, orgID, mode string) (artifact.Representation, error) {
	row, err := s.q.GetRepresentation(ctx, sqlcgen.GetRepresentationParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return artifact.Representation{}, ErrNotFound
	}
	if err != nil {
		return artifact.Representation{}, fmt.Errorf("storage: get representation %s: %w", id, err)
	}
	return representationFromRow(row), nil
}

// FindRepresentation resolves a representation by its natural key.
func (s *Store) FindRepresentation(ctx context.Context, artifactID string, kind artifact.RepresentationKind, processor string, page *int) (artifact.Representation, error) {
	row, err := s.q.FindRepresentation(ctx, sqlcgen.FindRepresentationParams{
		ArtifactID: artifactID, Kind: string(kind), Processor: processor, Page: pageColumn(page),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return artifact.Representation{}, ErrNotFound
	}
	if err != nil {
		return artifact.Representation{}, fmt.Errorf("storage: find representation of %s: %w", artifactID, err)
	}
	return representationFromRow(row), nil
}

// ListRepresentations returns an artifact's representations ordered by kind,
// then page (whole-artifact first), then id.
func (s *Store) ListRepresentations(ctx context.Context, artifactID, orgID, mode string) ([]artifact.Representation, error) {
	rows, err := s.q.ListRepresentations(ctx, sqlcgen.ListRepresentationsParams{ArtifactID: artifactID, OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list representations of %s: %w", artifactID, err)
	}
	out := make([]artifact.Representation, len(rows))
	for i, row := range rows {
		out[i] = representationFromRow(row)
	}
	return out, nil
}

// InsertRelation appends one relation. Both artifacts must already exist in
// the given organization and mode; otherwise ErrNotFound is returned and
// nothing is written. A duplicate relation is ignored.
func (s *Store) InsertRelation(ctx context.Context, orgID, mode string, rel artifact.Relation) error {
	n, err := s.q.CountArtifactsInScope(ctx, sqlcgen.CountArtifactsInScopeParams{
		Column1: []string{rel.FromID, rel.ToID}, OrgID: orgID, Mode: mode,
	})
	if err != nil {
		return fmt.Errorf("storage: check relation scope: %w", err)
	}
	want := int64(2)
	if rel.FromID == rel.ToID {
		want = 1
	}
	if n != want {
		return ErrNotFound
	}
	if err := s.q.InsertRelation(ctx, sqlcgen.InsertRelationParams{FromID: rel.FromID, ToID: rel.ToID, Kind: string(rel.Kind)}); err != nil {
		return fmt.Errorf("storage: insert relation %s -> %s: %w", rel.FromID, rel.ToID, err)
	}
	return nil
}

// ListRelations returns every relation the artifact is on either side of.
func (s *Store) ListRelations(ctx context.Context, artifactID string) ([]artifact.Relation, error) {
	rows, err := s.q.ListRelations(ctx, artifactID)
	if err != nil {
		return nil, fmt.Errorf("storage: list relations of %s: %w", artifactID, err)
	}
	out := make([]artifact.Relation, len(rows))
	for i, row := range rows {
		out[i] = artifact.Relation{FromID: row.FromID, ToID: row.ToID, Kind: artifact.RelationKind(row.Kind)}
	}
	return out, nil
}

// ListOrphanBlobs returns non-legacy blobs created before cutoff that no
// artifact or representation references.
func (s *Store) ListOrphanBlobs(ctx context.Context, cutoff time.Time, limit int32) ([]Blob, error) {
	rows, err := s.q.ListOrphanBlobs(ctx, sqlcgen.ListOrphanBlobsParams{CreatedAt: cutoff, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: list orphan blobs: %w", err)
	}
	out := make([]Blob, len(rows))
	for i, row := range rows {
		out[i] = blobFromRow(row)
	}
	return out, nil
}

// DeleteBlob removes a blob row. The caller deletes the object first.
func (s *Store) DeleteBlob(ctx context.Context, id string) error {
	if err := s.q.DeleteBlob(ctx, id); err != nil {
		return fmt.Errorf("storage: delete blob %s: %w", id, err)
	}
	return nil
}

func blobFromRow(row sqlcgen.Blob) Blob {
	return Blob{
		ID: row.ID, OrgID: row.OrgID, SHA256: row.Sha256, SizeBytes: row.SizeBytes,
		ObjectKey: row.ObjectKey, State: row.State, Legacy: row.Legacy, CreatedAt: row.CreatedAt,
	}
}

func artifactFromRow(row sqlcgen.Artifact) (artifact.Artifact, error) {
	var audience []string
	if len(row.Audience) != 0 {
		if err := json.Unmarshal(row.Audience, &audience); err != nil {
			return artifact.Artifact{}, fmt.Errorf("storage: decode audience of artifact %s: %w", row.ID, err)
		}
	}
	return artifact.Artifact{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, MandateID: row.MandateID, TaskID: deref(row.TaskID),
		Kind: artifact.Kind(row.Kind), MediaType: row.MediaType, Filename: row.Filename,
		SizeBytes: row.SizeBytes, SHA256: row.Sha256, BlobID: deref(row.BlobID),
		Source: artifact.Source{
			SourceInstanceID: row.SourceInstanceID, ExternalID: row.ExternalID, Version: row.Version,
			URI: row.Uri, RetrievedAt: row.RetrievedAt, ParentArtifactID: deref(row.ParentArtifactID),
			Security: artifact.SourceSecurity{
				Classification: artifact.Classification(row.Classification),
				Audience:       audience, AccessedAs: row.AccessedAs,
			},
		},
		State: artifact.State(row.State), CreatedAt: row.CreatedAt,
	}, nil
}

func representationFromRow(row sqlcgen.ArtifactRepresentation) artifact.Representation {
	var page *int
	if row.Page != 0 {
		p := int(row.Page)
		page = &p
	}
	return artifact.Representation{
		ID: row.ID, ArtifactID: row.ArtifactID, Kind: artifact.RepresentationKind(row.Kind),
		MediaType: row.MediaType, BlobID: deref(row.BlobID), SizeBytes: row.SizeBytes, SHA256: row.Sha256,
		Processor: row.Processor, Page: page, Text: row.Text,
	}
}

// pageColumn maps the domain's nil page (whole artifact) to the column's 0.
func pageColumn(page *int) int32 {
	if page == nil {
		return 0
	}
	return int32(*page)
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
