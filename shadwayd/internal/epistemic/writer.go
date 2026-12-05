package epistemic

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// MaxExcerptBytes bounds the excerpt stored on an evidence row. The column
// check is 4000 characters; this leaves room for multi-byte text.
const MaxExcerptBytes = 3000

// Excerpter resolves a locator to text. *artifactstore.Store implements it.
type Excerpter interface {
	Excerpt(ctx context.Context, scope artifact.Scope, l artifact.Locator, maxBytes int) (string, error)
}

// Writer creates evidence rows. It is the one write path for evidence: every
// writer (resolver, planner, ingress, human) goes through Cite so the
// locator is validated against a real artifact, the excerpt is taken from
// the stored text, and the quality is computed by the runtime.
type Writer struct {
	db       *storage.Store
	excerpts Excerpter
}

// NewWriter builds a writer. excerpts is nil when no artifact store is
// configured; Cite then stores an empty excerpt and cannot cite a character
// span.
func NewWriter(db *storage.Store, excerpts Excerpter) *Writer {
	return &Writer{db: db, excerpts: excerpts}
}

// Span is one citation to create.
type Span struct {
	// ID is the row id. It must be derived from the operation that writes
	// it, so a replay finds the row.
	ID      string
	Scope   artifact.Scope
	TaskID  string
	Locator artifact.Locator
	// Quality is stored as given. Compute it with Classify.
	Quality epistemic.Quality
	// CreatedBy is who chose the span: resolver, planner, human, or ingress.
	CreatedBy      string
	OperationID    string
	CounterpartyID string
	OriginGroup    string
	// Title overrides the artifact filename as the row's title.
	Title string
}

// Cite writes one evidence row for the span and returns the reference the
// runtime carries. The artifact must exist in the scope. The excerpt is
// read from the artifact's representations; a locator that addresses no
// stored text is refused.
func (w *Writer) Cite(ctx context.Context, sp Span) (shadway.EvidenceRef, error) {
	if sp.ID == "" || sp.Locator.ArtifactID == "" {
		return shadway.EvidenceRef{}, errors.New("epistemic: span needs an id and an artifact id")
	}
	if err := sp.Locator.Validate(); err != nil {
		return shadway.EvidenceRef{}, err
	}
	a, err := w.db.GetArtifactInMandate(ctx, sp.Locator.ArtifactID, sp.Scope.OrgID, sp.Scope.Mode, sp.Scope.MandateID)
	if err != nil {
		return shadway.EvidenceRef{}, fmt.Errorf("epistemic: cite %s: %w", sp.Locator.ArtifactID, err)
	}
	excerpt := ""
	if w.excerpts != nil && a.State == artifact.StateReady {
		excerpt, err = w.excerpts.Excerpt(ctx, sp.Scope, sp.Locator, MaxExcerptBytes)
		if err != nil && !errors.Is(err, artifact.ErrInvalidLocator) {
			return shadway.EvidenceRef{}, fmt.Errorf("epistemic: excerpt for %s: %w", sp.ID, err)
		}
		if errors.Is(err, artifact.ErrInvalidLocator) && !sp.Locator.WholeDocument {
			return shadway.EvidenceRef{}, err
		}
	}
	title := sp.Title
	if title == "" {
		title = a.Filename
	}
	if title == "" {
		title = string(a.Kind) + " " + a.ID
	}
	if len(title) > 500 {
		title = title[:500]
	}
	size, sha := a.SizeBytes, a.SHA256
	row := storage.Evidence{
		ID: sp.ID, OrgID: sp.Scope.OrgID, Mode: sp.Scope.Mode, MandateID: sp.Scope.MandateID,
		Type: legacyType(a.Kind), Title: title, ContentType: a.MediaType, SizeBytes: &size, SHA256: &sha,
		Source: a.Source.URI, ProducedBy: legacyProducedBy(sp.CreatedBy), CreatedAt: a.CreatedAt,
		ArtifactID: a.ID, RepresentationID: sp.Locator.RepresentationID, Locator: sp.Locator, Excerpt: excerpt,
		Quality: sp.Quality, Classification: a.Source.Security.Classification, TaskID: sp.TaskID,
		OperationID: sp.OperationID, CreatedBy: sp.CreatedBy, CounterpartyID: sp.CounterpartyID,
		OriginGroup: sp.OriginGroup,
	}
	if err := w.db.CreateEvidence(ctx, row); err != nil {
		return shadway.EvidenceRef{}, err
	}
	return RefOf(row, a), nil
}

// RefOf projects a stored evidence row and its artifact to the runtime's
// reference, with the excerpt cut to the reference bound.
func RefOf(e storage.Evidence, a artifact.Artifact) shadway.EvidenceRef {
	return shadway.EvidenceRef{
		ID: e.ID, ArtifactID: e.ArtifactID, Locator: e.Locator, Quality: e.Quality,
		Security: a.Source.Security, Title: e.Title, SourceURI: a.Source.URI, SHA256: a.SHA256,
		RetrievedAt: a.Source.RetrievedAt, Excerpt: truncateRunes(e.Excerpt, shadway.MaxEvidenceExcerptRunes),
		CounterpartyID: e.CounterpartyID, OriginGroup: e.OriginGroup,
	}
}

// DerivedEvidenceID returns the evidence id for the index-th span an
// operation writes.
func DerivedEvidenceID(operationID string, index int) string {
	return ids.Derived("evd", "evidence:"+operationID, index)
}

// legacyType maps an artifact kind onto the 0004 evidence type enum.
func legacyType(k artifact.Kind) string {
	switch k {
	case artifact.KindDocument, artifact.KindEmailAttachment:
		return "document"
	case artifact.KindEmailMessage, artifact.KindChatMessage:
		return "email"
	case artifact.KindTranscript:
		return "recording"
	case artifact.KindStructuredRecord:
		return "api_response"
	case artifact.KindWebPage:
		return "webpage"
	case artifact.KindImage, artifact.KindScreenshot:
		return "image"
	default:
		return "other"
	}
}

// legacyProducedBy maps the writer kind onto the 0004 produced_by enum.
func legacyProducedBy(createdBy string) string {
	switch createdBy {
	case "ingress", "human":
		return createdBy
	default:
		return "execution"
	}
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

// Compile-time proof the artifact store excerpts.
var _ Excerpter = (*artifactstore.Store)(nil)
