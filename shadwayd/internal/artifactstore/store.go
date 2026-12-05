// Package artifactstore implements artifact.Store over Postgres metadata and
// an object store for bytes.
//
// Write order is fixed: the body is spooled to a temp file and hashed; the
// object is written to the bucket; the blob row is upserted; the artifact row
// is inserted. A crash between any two steps leaves at most an unreferenced
// object or blob, which the garbage collector removes. It never leaves an
// artifact row without its bytes.
package artifactstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Config bounds the store.
type Config struct {
	// MaxBytes is the largest body Put accepts. Larger bodies fail with
	// artifact.ErrTooLarge.
	MaxBytes int64
	// MaxInlineTextBytes is how much extracted text is mirrored into the
	// representation row. The blob always holds the complete text.
	MaxInlineTextBytes int
	// SignedURLTTL is how long a content URL stays valid.
	SignedURLTTL time.Duration
	// SpoolDir is where bodies are spooled during Put; empty means os.TempDir.
	SpoolDir string
}

// Deps are the store's collaborators.
type Deps struct {
	DB      *storage.Store
	Objects objectstore.Store
	Clock   shadway.Clock
	// Processors run on ingestion to derive text. Nil means DefaultProcessors.
	Processors []Processor
}

// Store is the production artifact store.
type Store struct {
	db         *storage.Store
	objects    objectstore.Store
	clock      shadway.Clock
	cfg        Config
	processors []Processor
}

var _ artifact.Store = (*Store)(nil)

// New validates the dependencies and returns a store.
func New(d Deps, cfg Config) (*Store, error) {
	if d.DB == nil || d.Objects == nil || d.Clock == nil {
		return nil, errors.New("artifactstore: DB, Objects, and Clock are required")
	}
	if cfg.MaxBytes <= 0 || cfg.MaxInlineTextBytes <= 0 || cfg.SignedURLTTL <= 0 {
		return nil, errors.New("artifactstore: MaxBytes, MaxInlineTextBytes, and SignedURLTTL must be positive")
	}
	procs := d.Processors
	if procs == nil {
		procs = DefaultProcessors()
	}
	return &Store{db: d.DB, objects: d.Objects, clock: d.Clock, cfg: cfg, processors: procs}, nil
}

// TextStatus is what ingestion learned about an artifact's text.
type TextStatus string

// Text statuses reported on handles.
const (
	// TextExtracted: at least one extracted_text representation exists.
	TextExtracted TextStatus = "extracted"
	// TextNone: a processor handled the media type and found no text.
	TextNone TextStatus = "none"
	// TextUnsupported: no processor handles the media type.
	TextUnsupported TextStatus = "unsupported"
	// TextFailed: the processor returned an error. The artifact is stored; the
	// text is not.
	TextFailed TextStatus = "failed"
)

// Ingested is what Ingest returns.
type Ingested struct {
	Artifact        artifact.Artifact
	Representations []artifact.Representation
	TextStatus      TextStatus
	// ProcessorError is the processor's error message when TextStatus is
	// failed, for the operator log.
	ProcessorError string
}

// Ingest stores a pending artifact and derives its text. It is the one entry
// point executors and recorders use. When the pending carries Text and no
// Content, the text is the body. Ingest is idempotent under c.ID.
func (s *Store) Ingest(ctx context.Context, c artifact.Create, p artifact.Pending) (Ingested, error) {
	if err := p.Validate(); err != nil {
		return Ingested{}, err
	}
	c.Kind, c.MediaType, c.Filename, c.Source = p.Kind, p.MediaType, p.Filename, p.Source
	var body io.ReadCloser
	if p.Content != nil {
		if p.Content.Size() > s.cfg.MaxBytes {
			return Ingested{}, artifact.ErrTooLarge
		}
		rc, err := p.Content.Open()
		if err != nil {
			return Ingested{}, fmt.Errorf("artifactstore: open pending content: %w", err)
		}
		body = rc
	} else {
		body = io.NopCloser(strings.NewReader(p.Text))
	}
	defer body.Close()

	a, err := s.Put(ctx, c, body)
	if err != nil {
		return Ingested{}, err
	}
	out := Ingested{Artifact: a}

	// A producer-supplied text is authoritative: it is the extracted text of
	// the artifact, and no processor runs.
	if p.Content != nil && p.Text != "" {
		rep, err := s.putText(ctx, c.Scope, a.ID, "producer/1", nil, p.Text)
		if err != nil {
			return Ingested{}, err
		}
		out.Representations, out.TextStatus = []artifact.Representation{rep}, TextExtracted
		return out, nil
	}
	if p.Content == nil {
		// The body is the text; the plaintext processor turns it into the
		// extracted_text representation like any other text body.
		p.MediaType = "text/plain"
	}
	proc := s.processorFor(a.MediaType)
	if proc == nil {
		out.TextStatus = TextUnsupported
		return out, nil
	}
	reps, err := s.process(ctx, c.Scope, a, proc)
	switch {
	case errors.Is(err, ErrNoText):
		out.TextStatus = TextNone
	case err != nil:
		out.TextStatus, out.ProcessorError = TextFailed, err.Error()
	default:
		out.Representations, out.TextStatus = reps, TextExtracted
	}
	return out, nil
}

// Put streams r into the store under c. See the package comment for the write
// order and its crash safety.
func (s *Store) Put(ctx context.Context, c artifact.Create, r io.Reader) (artifact.Artifact, error) {
	if c.ID == "" || c.Scope.OrgID == "" || c.Scope.Mode == "" || c.Scope.MandateID == "" {
		return artifact.Artifact{}, errors.New("artifactstore: Create needs an id and a full scope")
	}
	if existing, err := s.db.GetArtifact(ctx, c.ID, c.Scope.OrgID, c.Scope.Mode); err == nil {
		return existing, nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return artifact.Artifact{}, err
	}

	spool, sum, size, err := s.spool(r)
	if err != nil {
		return artifact.Artifact{}, err
	}
	defer spool.Close()
	defer os.Remove(spool.Name())

	if existing, err := s.db.FindArtifactByIdentity(ctx, c.Scope.OrgID, c.Scope.Mode, c.Scope.MandateID, sum, c.Source); err == nil {
		return existing, nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return artifact.Artifact{}, err
	}

	blob, err := s.ensureBlob(ctx, c.Scope.OrgID, sum, size, spool, c.MediaType)
	if err != nil {
		return artifact.Artifact{}, err
	}
	now := s.clock.Now().UTC()
	a := artifact.Artifact{
		ID: c.ID, OrgID: c.Scope.OrgID, Mode: c.Scope.Mode, MandateID: c.Scope.MandateID, TaskID: c.TaskID,
		Kind: c.Kind, MediaType: c.MediaType, Filename: c.Filename, SizeBytes: size, SHA256: sum,
		BlobID: blob.ID, Source: c.Source, State: artifact.StateReady, CreatedAt: now,
	}
	if err := s.db.InsertArtifact(ctx, a, c.OperationID); err != nil {
		return artifact.Artifact{}, err
	}
	// The insert is "on conflict do nothing": read back whichever row holds
	// the id or the dedupe key.
	stored, err := s.db.GetArtifact(ctx, c.ID, c.Scope.OrgID, c.Scope.Mode)
	if errors.Is(err, storage.ErrNotFound) {
		stored, err = s.db.FindArtifactByIdentity(ctx, c.Scope.OrgID, c.Scope.Mode, c.Scope.MandateID, sum, c.Source)
	}
	if err != nil {
		return artifact.Artifact{}, fmt.Errorf("artifactstore: read back artifact %s: %w", c.ID, err)
	}
	return stored, nil
}

// Get reads an artifact within the scope. The mandate is part of the scope:
// an artifact of another mandate in the same tenant is not found.
func (s *Store) Get(ctx context.Context, scope artifact.Scope, id string) (artifact.Artifact, error) {
	a, err := s.db.GetArtifactInMandate(ctx, id, scope.OrgID, scope.Mode, scope.MandateID)
	if errors.Is(err, storage.ErrNotFound) {
		return artifact.Artifact{}, artifact.ErrNotFound
	}
	return a, err
}

// Open streams an artifact's bytes from the object store.
func (s *Store) Open(ctx context.Context, scope artifact.Scope, id string) (io.ReadCloser, artifact.Artifact, error) {
	a, err := s.Get(ctx, scope, id)
	if err != nil {
		return nil, artifact.Artifact{}, err
	}
	if a.State != artifact.StateReady {
		return nil, artifact.Artifact{}, artifact.ErrNotFound
	}
	blob, err := s.db.GetBlob(ctx, a.BlobID, a.OrgID)
	if err != nil {
		return nil, artifact.Artifact{}, err
	}
	obj, err := s.objects.Get(ctx, blob.ObjectKey)
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil, artifact.Artifact{}, artifact.ErrNotFound
	}
	if err != nil {
		return nil, artifact.Artifact{}, err
	}
	return obj.Body, a, nil
}

// ContentURL mints a short-lived URL for an artifact's bytes and returns when
// it expires. The URL is returned to the caller and never stored.
func (s *Store) ContentURL(ctx context.Context, scope artifact.Scope, id string) (string, time.Time, error) {
	a, err := s.Get(ctx, scope, id)
	if err != nil {
		return "", time.Time{}, err
	}
	if a.State != artifact.StateReady {
		return "", time.Time{}, artifact.ErrNotFound
	}
	blob, err := s.db.GetBlob(ctx, a.BlobID, a.OrgID)
	if err != nil {
		return "", time.Time{}, err
	}
	expires := s.clock.Now().UTC().Add(s.cfg.SignedURLTTL)
	u, err := s.objects.SignedURL(ctx, blob.ObjectKey, s.cfg.SignedURLTTL, a.Filename)
	if err != nil {
		return "", time.Time{}, err
	}
	return u, expires, nil
}

// List returns a page of the mandate's artifacts, newest first.
func (s *Store) List(ctx context.Context, scope artifact.Scope, limit int32, afterCreated *time.Time, afterID *string) ([]artifact.Artifact, error) {
	return s.db.ListMandateArtifacts(ctx, scope.OrgID, scope.Mode, scope.MandateID, limit, afterCreated, afterID)
}

// PutRepresentation stores a derived representation. The text is mirrored
// inline up to MaxInlineTextBytes and written whole to the object store.
func (s *Store) PutRepresentation(ctx context.Context, scope artifact.Scope, c artifact.CreateRepresentation, r io.Reader) (artifact.Representation, error) {
	if _, err := s.Get(ctx, scope, c.ArtifactID); err != nil {
		return artifact.Representation{}, err
	}
	if existing, err := s.db.GetRepresentation(ctx, c.ID, scope.OrgID, scope.Mode); err == nil {
		return existing, nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return artifact.Representation{}, err
	}
	spool, sum, size, err := s.spool(r)
	if err != nil {
		return artifact.Representation{}, err
	}
	defer spool.Close()
	defer os.Remove(spool.Name())

	blob, err := s.ensureBlob(ctx, scope.OrgID, sum, size, spool, c.MediaType)
	if err != nil {
		return artifact.Representation{}, err
	}
	inline, err := readBounded(spool, size, s.cfg.MaxInlineTextBytes)
	if err != nil {
		return artifact.Representation{}, err
	}
	rep := artifact.Representation{
		ID: c.ID, ArtifactID: c.ArtifactID, Kind: c.Kind, MediaType: c.MediaType, BlobID: blob.ID,
		SizeBytes: size, SHA256: sum, Processor: c.Processor, Page: c.Page, Text: inline,
	}
	if err := s.db.InsertRepresentation(ctx, scope.OrgID, scope.Mode, rep, s.clock.Now().UTC()); err != nil {
		return artifact.Representation{}, err
	}
	stored, err := s.db.GetRepresentation(ctx, c.ID, scope.OrgID, scope.Mode)
	if errors.Is(err, storage.ErrNotFound) {
		stored, err = s.db.FindRepresentation(ctx, c.ArtifactID, c.Kind, c.Processor, c.Page)
	}
	if err != nil {
		return artifact.Representation{}, fmt.Errorf("artifactstore: read back representation %s: %w", c.ID, err)
	}
	return stored, nil
}

// GetRepresentation reads one representation within the scope.
func (s *Store) GetRepresentation(ctx context.Context, scope artifact.Scope, id string) (artifact.Representation, error) {
	rep, err := s.db.GetRepresentation(ctx, id, scope.OrgID, scope.Mode)
	if errors.Is(err, storage.ErrNotFound) {
		return artifact.Representation{}, artifact.ErrNotFound
	}
	if err != nil {
		return artifact.Representation{}, err
	}
	if _, err := s.Get(ctx, scope, rep.ArtifactID); err != nil {
		return artifact.Representation{}, err
	}
	return rep, nil
}

// Representations lists an artifact's representations.
func (s *Store) Representations(ctx context.Context, scope artifact.Scope, artifactID string) ([]artifact.Representation, error) {
	if _, err := s.Get(ctx, scope, artifactID); err != nil {
		return nil, err
	}
	return s.db.ListRepresentations(ctx, artifactID, scope.OrgID, scope.Mode)
}

// Excerpt resolves a locator to text. Offsets are rune offsets into the
// representation's text. A whole-document or page locator without a
// representation id resolves to the artifact's extracted_text representations
// in page order.
func (s *Store) Excerpt(ctx context.Context, scope artifact.Scope, l artifact.Locator, maxBytes int) (string, error) {
	if err := l.Validate(); err != nil {
		return "", fmt.Errorf("%w: %v", artifact.ErrInvalidLocator, err)
	}
	if l.Field != "" {
		return "", fmt.Errorf("%w: field locators are not supported", artifact.ErrInvalidLocator)
	}
	if l.RepresentationID != "" {
		rep, err := s.GetRepresentation(ctx, scope, l.RepresentationID)
		if err != nil {
			return "", err
		}
		if rep.ArtifactID != l.ArtifactID {
			return "", fmt.Errorf("%w: representation belongs to another artifact", artifact.ErrInvalidLocator)
		}
		text, err := s.fullText(ctx, scope.OrgID, rep)
		if err != nil {
			return "", err
		}
		return sliceRunes(text, l, maxBytes), nil
	}
	reps, err := s.Representations(ctx, scope, l.ArtifactID)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, rep := range reps {
		if rep.Kind != artifact.RepresentationExtractedText {
			continue
		}
		if l.Page != nil && (rep.Page == nil || *rep.Page != *l.Page) {
			continue
		}
		text, err := s.fullText(ctx, scope.OrgID, rep)
		if err != nil {
			return "", err
		}
		parts = append(parts, text)
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("%w: artifact has no extracted text for this locator", artifact.ErrInvalidLocator)
	}
	return sliceRunes(strings.Join(parts, "\n"), l, maxBytes), nil
}

// Relate records a relation. Both artifacts must be in the scope's tenant.
func (s *Store) Relate(ctx context.Context, scope artifact.Scope, rel artifact.Relation) error {
	err := s.db.InsertRelation(ctx, scope.OrgID, scope.Mode, rel)
	if errors.Is(err, storage.ErrNotFound) {
		return artifact.ErrNotFound
	}
	return err
}

// Relations lists an artifact's relations.
func (s *Store) Relations(ctx context.Context, scope artifact.Scope, artifactID string) ([]artifact.Relation, error) {
	if _, err := s.Get(ctx, scope, artifactID); err != nil {
		return nil, err
	}
	return s.db.ListRelations(ctx, artifactID)
}

// CollectGarbage deletes non-legacy blobs older than cutoff that nothing
// references: the object first, then the row. It returns how many it removed.
func (s *Store) CollectGarbage(ctx context.Context, cutoff time.Time, limit int32) (int, error) {
	orphans, err := s.db.ListOrphanBlobs(ctx, cutoff, limit)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, b := range orphans {
		if err := s.objects.Delete(ctx, b.ObjectKey); err != nil {
			return removed, fmt.Errorf("artifactstore: delete object %s: %w", b.ObjectKey, err)
		}
		if err := s.db.DeleteBlob(ctx, b.ID); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// spool copies r into a temp file, hashing as it goes and refusing past the
// ceiling. The caller closes and removes the file.
func (s *Store) spool(r io.Reader) (*os.File, string, int64, error) {
	f, err := os.CreateTemp(s.cfg.SpoolDir, "shadway-artifact-*")
	if err != nil {
		return nil, "", 0, fmt.Errorf("artifactstore: create spool: %w", err)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, s.cfg.MaxBytes+1))
	if err == nil && n > s.cfg.MaxBytes {
		err = artifact.ErrTooLarge
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		if errors.Is(err, artifact.ErrTooLarge) {
			return nil, "", 0, err
		}
		return nil, "", 0, fmt.Errorf("artifactstore: spool body: %w", err)
	}
	return f, hex.EncodeToString(h.Sum(nil)), n, nil
}

// ensureBlob makes sure the organization has a ready blob for the hash. The
// object is written only when the bucket does not already hold it; the row is
// upserted after the object exists.
func (s *Store) ensureBlob(ctx context.Context, orgID, sum string, size int64, spool *os.File, mediaType string) (storage.Blob, error) {
	key := "orgs/" + orgID + "/blobs/sha256/" + sum
	if _, err := s.objects.Stat(ctx, key); errors.Is(err, objectstore.ErrNotFound) {
		if _, err := spool.Seek(0, io.SeekStart); err != nil {
			return storage.Blob{}, fmt.Errorf("artifactstore: rewind spool: %w", err)
		}
		if err := s.objects.Put(ctx, key, spool, size, mediaType); err != nil {
			return storage.Blob{}, err
		}
	} else if err != nil {
		return storage.Blob{}, err
	}
	return s.db.UpsertBlob(ctx, storage.Blob{
		ID: ids.Derived("blb", "blob:"+orgID+":"+sum, 0), OrgID: orgID, SHA256: sum,
		SizeBytes: size, ObjectKey: key, CreatedAt: s.clock.Now().UTC(),
	})
}

func (s *Store) processorFor(mediaType string) Processor {
	for _, p := range s.processors {
		if p.Handles(mediaType) {
			return p
		}
	}
	return nil
}

// process runs the processor over the artifact's bytes and stores one
// extracted_text representation per extracted unit.
func (s *Store) process(ctx context.Context, scope artifact.Scope, a artifact.Artifact, proc Processor) ([]artifact.Representation, error) {
	rc, _, err := s.Open(ctx, scope, a.ID)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	spool, _, size, err := s.spool(rc)
	if err != nil {
		return nil, err
	}
	defer spool.Close()
	defer os.Remove(spool.Name())

	units, err := proc.Process(ctx, spool, size, int(s.cfg.MaxBytes))
	if err != nil {
		return nil, err
	}
	reps := make([]artifact.Representation, 0, len(units))
	for _, u := range units {
		rep, err := s.putText(ctx, scope, a.ID, proc.Name(), u.Page, u.Text)
		if err != nil {
			return nil, err
		}
		reps = append(reps, rep)
	}
	return reps, nil
}

func (s *Store) putText(ctx context.Context, scope artifact.Scope, artifactID, processor string, page *int, text string) (artifact.Representation, error) {
	idx := 0
	if page != nil {
		idx = *page
	}
	return s.PutRepresentation(ctx, scope, artifact.CreateRepresentation{
		ID:         ids.Derived("rep", artifactID+"|"+string(artifact.RepresentationExtractedText)+"|"+processor, idx),
		ArtifactID: artifactID, Kind: artifact.RepresentationExtractedText,
		MediaType: "text/plain; charset=utf-8", Processor: processor, Page: page,
	}, strings.NewReader(text))
}

// fullText returns a representation's complete text. The inline mirror is
// returned when it holds the whole text; otherwise the blob is read.
func (s *Store) fullText(ctx context.Context, orgID string, rep artifact.Representation) (string, error) {
	if int64(len(rep.Text)) >= rep.SizeBytes || rep.BlobID == "" {
		return rep.Text, nil
	}
	blob, err := s.db.GetBlob(ctx, rep.BlobID, orgID)
	if err != nil {
		return "", err
	}
	obj, err := s.objects.Get(ctx, blob.ObjectKey)
	if err != nil {
		return "", err
	}
	defer obj.Body.Close()
	b, err := io.ReadAll(obj.Body)
	if err != nil {
		return "", fmt.Errorf("artifactstore: read representation blob: %w", err)
	}
	return string(b), nil
}

// sliceRunes applies the locator's rune span to text and bounds the result.
func sliceRunes(text string, l artifact.Locator, maxBytes int) string {
	if !l.WholeDocument && l.CharEnd > l.CharStart {
		runes := []rune(text)
		start, end := l.CharStart, l.CharEnd
		if start > len(runes) {
			start = len(runes)
		}
		if end > len(runes) {
			end = len(runes)
		}
		text = string(runes[start:end])
	}
	if len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}
