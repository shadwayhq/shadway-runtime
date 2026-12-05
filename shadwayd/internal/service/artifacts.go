package service

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrArtifactsUnavailable is returned by every Artifacts use-case when the
// deployment has no object store.
var ErrArtifactsUnavailable = errors.New("service: artifact store is not configured")

// Artifacts is the use-cases behind the artifact endpoints. Reads are scoped
// to the caller's tenant; the one write, Upload, records the caller as the
// source.
type Artifacts struct {
	store     *storage.Store
	artifacts *artifactstore.Store
	clock     shadway.Clock
}

// NewArtifacts builds the artifact use-cases. artifacts is nil when no object
// store is configured; every use-case then returns ErrArtifactsUnavailable.
func NewArtifacts(store *storage.Store, artifacts *artifactstore.Store, clock shadway.Clock) *Artifacts {
	return &Artifacts{store: store, artifacts: artifacts, clock: clock}
}

// ArtifactView is an artifact with its representations.
type ArtifactView struct {
	Artifact        artifact.Artifact
	Representations []artifact.Representation
}

// Artifact reads one artifact within the caller's organization and mode.
func (s *Artifacts) Artifact(ctx context.Context, orgID, mode, id string) (ArtifactView, error) {
	if s.artifacts == nil {
		return ArtifactView{}, ErrArtifactsUnavailable
	}
	a, err := s.store.GetArtifact(ctx, id, orgID, mode)
	if err != nil {
		return ArtifactView{}, err
	}
	reps, err := s.store.ListRepresentations(ctx, a.ID, orgID, mode)
	if err != nil {
		return ArtifactView{}, err
	}
	return ArtifactView{Artifact: a, Representations: reps}, nil
}

// ContentURL mints a short-lived URL for the artifact's bytes.
func (s *Artifacts) ContentURL(ctx context.Context, orgID, mode, id string) (string, time.Time, error) {
	if s.artifacts == nil {
		return "", time.Time{}, ErrArtifactsUnavailable
	}
	a, err := s.store.GetArtifact(ctx, id, orgID, mode)
	if err != nil {
		return "", time.Time{}, err
	}
	u, expires, err := s.artifacts.ContentURL(ctx, artifact.Scope{OrgID: orgID, Mode: mode, MandateID: a.MandateID}, id)
	if errors.Is(err, artifact.ErrNotFound) {
		return "", time.Time{}, storage.ErrNotFound
	}
	return u, expires, err
}

// ArtifactPage is one page of artifacts plus whether more follow and the
// resume cursor.
type ArtifactPage struct {
	Artifacts  []ArtifactView
	HasMore    bool
	NextCursor string
}

// ListMandateArtifacts returns a page of one mandate's artifacts, newest
// first. An unknown mandate yields an empty page: the listing is scoped to the
// caller's tenant, so absence and non-existence are indistinguishable.
func (s *Artifacts) ListMandateArtifacts(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (ArtifactPage, error) {
	if s.artifacts == nil {
		return ArtifactPage{}, ErrArtifactsUnavailable
	}
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return ArtifactPage{}, err
	}
	rows, err := s.store.ListMandateArtifacts(ctx, orgID, mode, mandateID, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return ArtifactPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(a artifact.Artifact) (time.Time, string) {
		return a.CreatedAt, a.ID
	})
	views := make([]ArtifactView, len(page))
	for i, a := range page {
		reps, err := s.store.ListRepresentations(ctx, a.ID, orgID, mode)
		if err != nil {
			return ArtifactPage{}, err
		}
		views[i] = ArtifactView{Artifact: a, Representations: reps}
	}
	return ArtifactPage{Artifacts: views, HasMore: hasMore, NextCursor: next}, nil
}

// Upload is what a caller supplies with a file.
type Upload struct {
	Kind      artifact.Kind
	MediaType string
	Filename  string
	// Body is the file; Upload reads it to the end.
	Body io.Reader
}

// Upload stores a caller-supplied file as an artifact of the mandate. The
// mandate must belong to the caller's tenant.
func (s *Artifacts) Upload(ctx context.Context, orgID, mode, mandateID, actorID string, up Upload) (ArtifactView, error) {
	if s.artifacts == nil {
		return ArtifactView{}, ErrArtifactsUnavailable
	}
	if _, err := s.store.GetMandate(ctx, mandateID, orgID, mode); err != nil {
		return ArtifactView{}, err
	}
	kind := up.Kind
	if kind == "" {
		kind = artifact.KindDocument
	}
	mediaType := up.MediaType
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	now := s.clock.Now().UTC()
	got, err := s.artifacts.Ingest(ctx, artifact.Create{
		ID: ids.New("art"), Scope: artifact.Scope{OrgID: orgID, Mode: mode, MandateID: mandateID},
		OperationID: "upload:" + actorID + ":" + now.Format(time.RFC3339Nano),
	}, artifact.Pending{
		Kind: kind, MediaType: mediaType, Filename: up.Filename,
		Source: artifact.Source{
			SourceInstanceID: source.HumanInstanceID(orgID, mode), ExternalID: "", RetrievedAt: now,
			Security: artifact.SourceSecurity{Classification: artifact.ClassificationInternal, AccessedAs: actorID},
		},
		Content: readerContent{r: up.Body},
	})
	if err != nil {
		return ArtifactView{}, err
	}
	return ArtifactView{Artifact: got.Artifact, Representations: got.Representations}, nil
}

// readerContent adapts a one-shot request body to artifact.Content. Open
// returns the same reader each time; Ingest opens it exactly once.
type readerContent struct{ r io.Reader }

func (c readerContent) Open() (io.ReadCloser, error) { return io.NopCloser(c.r), nil }

func (readerContent) Size() int64 { return -1 }
