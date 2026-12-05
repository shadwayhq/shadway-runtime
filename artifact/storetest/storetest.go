// Package storetest is the conformance suite every artifact.Store must pass.
// It pins the behaviors the runtime relies on — streaming puts, idempotency
// under retry, in-scope dedupe, tenant isolation, and the size ceiling — so an
// implementation over any backend proves the same contract.
package storetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
)

// Harness is what a store implementation gives the suite.
type Harness struct {
	// Store is the implementation under test.
	Store artifact.Store
	// Scope and OtherScope are two tenant slices the store accepts writes for.
	// They must differ in OrgID.
	Scope, OtherScope artifact.Scope
	// MaxBytes is the ceiling the store was configured with; the suite writes
	// MaxBytes+1 and expects ErrTooLarge.
	MaxBytes int64
	// NewID mints an id with the given prefix ("art", "rep").
	NewID func(prefix string) string
}

// Run executes the suite. Harness values are read once per subtest; the store
// must tolerate the suite's writes coexisting.
func Run(t *testing.T, h Harness) {
	t.Helper()
	if h.Scope.OrgID == h.OtherScope.OrgID {
		t.Fatal("storetest: Scope and OtherScope must differ in OrgID")
	}
	t.Run("PutStreamsAndHashes", func(t *testing.T) { testPut(t, h) })
	t.Run("PutIsIdempotentByID", func(t *testing.T) { testIdempotent(t, h) })
	t.Run("PutDedupesWithinScope", func(t *testing.T) { testDedupe(t, h) })
	t.Run("ScopesAreIsolated", func(t *testing.T) { testIsolation(t, h) })
	t.Run("CeilingRefuses", func(t *testing.T) { testCeiling(t, h) })
	t.Run("RepresentationsAndExcerpt", func(t *testing.T) { testRepresentations(t, h) })
	t.Run("Relations", func(t *testing.T) { testRelations(t, h) })
}

func create(h Harness, scope artifact.Scope, externalID string) artifact.Create {
	return artifact.Create{
		ID: h.NewID("art"), Scope: scope, Kind: artifact.KindDocument,
		MediaType: "text/plain", Filename: "note.txt",
		Source: artifact.Source{
			SourceInstanceID: "src_test", ExternalID: externalID,
			RetrievedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
			Security:    artifact.SourceSecurity{Classification: artifact.ClassificationInternal},
		},
		OperationID: "op:" + externalID,
	}
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func testPut(t *testing.T, h Harness) {
	ctx := context.Background()
	body := bytes.Repeat([]byte("streamed body "), 1000)
	c := create(h, h.Scope, "put-1")
	a, err := h.Store.Put(ctx, c, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if a.ID != c.ID || a.SHA256 != digest(body) || a.SizeBytes != int64(len(body)) {
		t.Fatalf("Put returned %+v; want id %s sha %s size %d", a, c.ID, digest(body), len(body))
	}
	if a.State != artifact.StateReady || a.BlobID == "" {
		t.Fatalf("Put returned state %q blob %q; want ready with a blob", a.State, a.BlobID)
	}
	rc, got, err := h.Store.Open(ctx, h.Scope, a.ID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rc.Close()
	read, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(read, body) || got.ID != a.ID {
		t.Fatal("Open returned different bytes or artifact")
	}
}

func testIdempotent(t *testing.T, h Harness) {
	ctx := context.Background()
	c := create(h, h.Scope, "idem-1")
	first, err := h.Store.Put(ctx, c, strings.NewReader("first"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	// A replay of the same operation (same id) must find the row it wrote,
	// even if the body differs because a producer re-fetched.
	again, err := h.Store.Put(ctx, c, strings.NewReader("first"))
	if err != nil {
		t.Fatalf("replayed Put: %v", err)
	}
	if again.ID != first.ID || again.SHA256 != first.SHA256 {
		t.Fatalf("replayed Put returned %+v; want %+v", again, first)
	}
}

func testDedupe(t *testing.T, h Harness) {
	ctx := context.Background()
	body := []byte("identical bytes, identical source identity")
	c1 := create(h, h.Scope, "dedupe-1")
	c1.Source.Version = "v1"
	a1, err := h.Store.Put(ctx, c1, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	c2 := create(h, h.Scope, "dedupe-1")
	c2.Source.Version = "v1"
	a2, err := h.Store.Put(ctx, c2, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("second Put: %v", err)
	}
	if a2.ID != a1.ID {
		t.Fatalf("same bytes and source identity created a second artifact %s (first %s)", a2.ID, a1.ID)
	}
	// A different version of the same external object is a different artifact
	// sharing the same blob.
	c3 := create(h, h.Scope, "dedupe-1")
	c3.Source.Version = "v2"
	a3, err := h.Store.Put(ctx, c3, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("third Put: %v", err)
	}
	if a3.ID == a1.ID || a3.BlobID != a1.BlobID {
		t.Fatalf("new version: got id %s blob %s; want a new id sharing blob %s", a3.ID, a3.BlobID, a1.BlobID)
	}
}

func testIsolation(t *testing.T, h Harness) {
	ctx := context.Background()
	body := []byte("cross-tenant bytes")
	a, err := h.Store.Put(ctx, create(h, h.Scope, "iso-1"), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := h.Store.Get(ctx, h.OtherScope, a.ID); !errors.Is(err, artifact.ErrNotFound) {
		t.Fatalf("Get from another org: got %v; want ErrNotFound", err)
	}
	if _, _, err := h.Store.Open(ctx, h.OtherScope, a.ID); !errors.Is(err, artifact.ErrNotFound) {
		t.Fatalf("Open from another org: got %v; want ErrNotFound", err)
	}
	// Identical bytes in another org never share an artifact: dedupe is in-org.
	b, err := h.Store.Put(ctx, create(h, h.OtherScope, "iso-1"), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Put in other org: %v", err)
	}
	if b.ID == a.ID || b.BlobID == a.BlobID {
		t.Fatalf("other org shares artifact %s / blob %s", b.ID, b.BlobID)
	}
}

func testCeiling(t *testing.T, h Harness) {
	ctx := context.Background()
	over := io.LimitReader(zeroReader{}, h.MaxBytes+1)
	c := create(h, h.Scope, "ceiling-1")
	if _, err := h.Store.Put(ctx, c, over); !errors.Is(err, artifact.ErrTooLarge) {
		t.Fatalf("Put over ceiling: got %v; want ErrTooLarge", err)
	}
	// A refused put leaves nothing visible.
	if _, err := h.Store.Get(ctx, h.Scope, c.ID); !errors.Is(err, artifact.ErrNotFound) {
		t.Fatalf("Get after refused put: got %v; want ErrNotFound", err)
	}
}

func testRepresentations(t *testing.T, h Harness) {
	ctx := context.Background()
	a, err := h.Store.Put(ctx, create(h, h.Scope, "rep-1"), strings.NewReader("%PDF-stand-in"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	text := "The award is conditioned on continued enrollment. Nothing here requires repayment."
	page := 3
	rep, err := h.Store.PutRepresentation(ctx, h.Scope, artifact.CreateRepresentation{
		ID: h.NewID("rep"), ArtifactID: a.ID, Kind: artifact.RepresentationExtractedText,
		MediaType: "text/plain", Processor: "test/1", Page: &page,
	}, strings.NewReader(text))
	if err != nil {
		t.Fatalf("PutRepresentation: %v", err)
	}
	if rep.ArtifactID != a.ID || rep.Text != text || rep.Page == nil || *rep.Page != 3 {
		t.Fatalf("PutRepresentation returned %+v", rep)
	}
	got, err := h.Store.GetRepresentation(ctx, h.Scope, rep.ID)
	if err != nil || got.SHA256 != digest([]byte(text)) {
		t.Fatalf("GetRepresentation: %v / %+v", err, got)
	}
	list, err := h.Store.Representations(ctx, h.Scope, a.ID)
	if err != nil || len(list) != 1 || list[0].ID != rep.ID {
		t.Fatalf("Representations: %v / %+v", err, list)
	}
	if _, err := h.Store.GetRepresentation(ctx, h.OtherScope, rep.ID); !errors.Is(err, artifact.ErrNotFound) {
		t.Fatalf("GetRepresentation from another org: got %v; want ErrNotFound", err)
	}

	start := strings.Index(text, "Nothing")
	loc := artifact.Locator{ArtifactID: a.ID, RepresentationID: rep.ID, CharStart: start, CharEnd: len(text)}
	ex, err := h.Store.Excerpt(ctx, h.Scope, loc, 1<<10)
	if err != nil || ex != text[start:] {
		t.Fatalf("Excerpt: %v / %q", err, ex)
	}
	ex, err = h.Store.Excerpt(ctx, h.Scope, loc, 7)
	if err != nil || ex != "Nothing" {
		t.Fatalf("Excerpt bounded: %v / %q; want %q", err, ex, "Nothing")
	}
	whole := artifact.Locator{ArtifactID: a.ID, WholeDocument: true}
	ex, err = h.Store.Excerpt(ctx, h.Scope, whole, 1<<10)
	if err != nil || ex != text {
		t.Fatalf("Excerpt whole document: %v / %q", err, ex)
	}
	if _, err := h.Store.Excerpt(ctx, h.Scope, artifact.Locator{ArtifactID: a.ID}, 10); !errors.Is(err, artifact.ErrInvalidLocator) {
		t.Fatalf("Excerpt with empty locator: got %v; want ErrInvalidLocator", err)
	}
}

func testRelations(t *testing.T, h Harness) {
	ctx := context.Background()
	msg, err := h.Store.Put(ctx, create(h, h.Scope, "rel-msg"), strings.NewReader("message"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	att, err := h.Store.Put(ctx, create(h, h.Scope, "rel-att"), strings.NewReader("attachment"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	rel := artifact.Relation{FromID: att.ID, ToID: msg.ID, Kind: artifact.RelationAttachmentOf}
	if err := h.Store.Relate(ctx, h.Scope, rel); err != nil {
		t.Fatalf("Relate: %v", err)
	}
	if err := h.Store.Relate(ctx, h.Scope, rel); err != nil {
		t.Fatalf("Relate again: %v", err)
	}
	for _, id := range []string{att.ID, msg.ID} {
		rels, err := h.Store.Relations(ctx, h.Scope, id)
		if err != nil || len(rels) != 1 || rels[0] != rel {
			t.Fatalf("Relations(%s): %v / %+v", id, err, rels)
		}
	}
	if err := h.Store.Relate(ctx, h.OtherScope, rel); !errors.Is(err, artifact.ErrNotFound) {
		t.Fatalf("Relate across orgs: got %v; want ErrNotFound", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}
