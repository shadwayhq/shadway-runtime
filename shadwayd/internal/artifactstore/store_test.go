package artifactstore_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/artifact/storetest"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

const maxBytes = 64 << 10

func fixture(t *testing.T) (*artifactstore.Store, *memstore.Store, dbtest.Tenant, dbtest.Tenant) {
	t.Helper()
	pool := dbtest.Pool(t)
	db, err := storage.New(context.Background(), os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(db.Close)
	objects := memstore.New()
	store, err := artifactstore.New(artifactstore.Deps{
		DB: db, Objects: objects, Clock: fixedClock{t: time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)},
	}, artifactstore.Config{MaxBytes: maxBytes, MaxInlineTextBytes: 1 << 10, SignedURLTTL: 10 * time.Minute})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return store, objects, dbtest.SeedTenant(t, pool), dbtest.SeedTenant(t, pool)
}

func scopeOf(tn dbtest.Tenant) artifact.Scope {
	return artifact.Scope{OrgID: tn.OrgID, Mode: "test", MandateID: tn.MandateID}
}

// TestConformance runs the shared artifact.Store suite against the Postgres +
// object store implementation.
func TestConformance(t *testing.T) {
	store, _, a, b := fixture(t)
	storetest.Run(t, storetest.Harness{
		Store: store, Scope: scopeOf(a), OtherScope: scopeOf(b), MaxBytes: maxBytes, NewID: ids.New,
	})
}

func pending(kind artifact.Kind, mediaType string, body []byte) artifact.Pending {
	return artifact.Pending{
		Kind: kind, MediaType: mediaType, Filename: "f",
		Source: artifact.Source{
			SourceInstanceID: "src_test", ExternalID: fmt.Sprintf("%x", body[:min(8, len(body))]),
			RetrievedAt: time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC),
			Security:    artifact.SourceSecurity{Classification: artifact.ClassificationInternal},
		},
		Content: artifact.FromBytes(body),
	}
}

// TestIngestDerivesText proves each processor produces extracted_text
// representations the excerpt path can address, and that a body with no text
// layer and an unsupported media type are reported, not failed.
func TestIngestDerivesText(t *testing.T) {
	store, _, tn, _ := fixture(t)
	ctx := context.Background()
	scope := scopeOf(tn)

	cases := []struct {
		name       string
		p          artifact.Pending
		wantStatus artifactstore.TextStatus
		wantPages  int
		wantText   string
	}{
		{
			name:       "plain text",
			p:          pending(artifact.KindDocument, "text/plain", []byte("Balance due: $7,401.49\n")),
			wantStatus: artifactstore.TextExtracted, wantPages: 1, wantText: "Balance due: $7,401.49",
		},
		{
			name: "html drops markup and scripts",
			p: pending(artifact.KindWebPage, "text/html; charset=utf-8",
				[]byte(`<html><head><title>x</title><script>evil()</script></head><body><h1>Withdrawal</h1><p>Refunds are <b>prorated</b>.</p></body></html>`)),
			wantStatus: artifactstore.TextExtracted, wantPages: 1, wantText: "Withdrawal\nRefunds are prorated.",
		},
		{
			name:       "pdf yields one representation per page",
			p:          pending(artifact.KindDocument, "application/pdf", minimalPDF("Page one text", "No repayment clause")),
			wantStatus: artifactstore.TextExtracted, wantPages: 2, wantText: "No repayment clause",
		},
		{
			name:       "pdf without a text layer",
			p:          pending(artifact.KindDocument, "application/pdf", minimalPDF()),
			wantStatus: artifactstore.TextNone,
		},
		{
			name:       "unsupported media type",
			p:          pending(artifact.KindImage, "image/png", []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 3}),
			wantStatus: artifactstore.TextUnsupported,
		},
		{
			name: "text-only pending",
			p: artifact.Pending{
				Kind: artifact.KindEmailMessage, MediaType: "text/plain", Text: "We are checking with NSF.",
				Source: artifact.Source{
					SourceInstanceID: "src_test", ExternalID: "msg-1",
					RetrievedAt: time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC),
					Security:    artifact.SourceSecurity{Classification: artifact.ClassificationConfidential},
				},
			},
			wantStatus: artifactstore.TextExtracted, wantPages: 1, wantText: "We are checking with NSF.",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := store.Ingest(ctx, artifact.Create{ID: ids.Derived("art", "ingest:"+tn.MandateID, i), Scope: scope, OperationID: "ingest"}, tc.p)
			if err != nil {
				t.Fatalf("Ingest: %v", err)
			}
			if got.TextStatus != tc.wantStatus {
				t.Fatalf("TextStatus = %q (%s); want %q", got.TextStatus, got.ProcessorError, tc.wantStatus)
			}
			if len(got.Representations) != tc.wantPages {
				t.Fatalf("representations = %d; want %d", len(got.Representations), tc.wantPages)
			}
			if tc.wantText == "" {
				return
			}
			whole, err := store.Excerpt(ctx, scope, artifact.Locator{ArtifactID: got.Artifact.ID, WholeDocument: true}, 1<<16)
			if err != nil {
				t.Fatalf("Excerpt: %v", err)
			}
			if !strings.Contains(whole, tc.wantText) {
				t.Fatalf("excerpt %q does not contain %q", whole, tc.wantText)
			}
			if got.Artifact.Source.Security.Classification != tc.p.Source.Security.Classification {
				t.Fatalf("classification %q not carried", got.Artifact.Source.Security.Classification)
			}
		})
	}

	// The PDF's second page is addressable on its own.
	pdfID := ids.Derived("art", "ingest:"+tn.MandateID, 2)
	page := 2
	ex, err := store.Excerpt(ctx, scope, artifact.Locator{ArtifactID: pdfID, Page: &page}, 1<<16)
	if err != nil || ex != "No repayment clause" {
		t.Fatalf("page excerpt: %q, %v", ex, err)
	}
}

// TestIngestIsIdempotent proves a replayed ingestion under the same
// operation returns the same artifact and representations.
func TestIngestIsIdempotent(t *testing.T) {
	store, objects, tn, _ := fixture(t)
	ctx := context.Background()
	opID := "replay:" + tn.MandateID
	c := artifact.Create{ID: ids.Derived("art", opID, 0), Scope: scopeOf(tn), OperationID: opID}
	p := pending(artifact.KindDocument, "text/plain", []byte("same body"))
	first, err := store.Ingest(ctx, c, p)
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	before := objects.Len()
	second, err := store.Ingest(ctx, c, p)
	if err != nil {
		t.Fatalf("replayed Ingest: %v", err)
	}
	if second.Artifact.ID != first.Artifact.ID || len(second.Representations) != 1 || second.Representations[0].ID != first.Representations[0].ID {
		t.Fatalf("replay diverged: %+v vs %+v", second, first)
	}
	if objects.Len() != before {
		t.Fatalf("replay wrote %d new objects", objects.Len()-before)
	}
}

// TestContentURLAndGarbage proves a content URL is minted from the blob's key
// and that the collector removes only unreferenced blobs.
func TestContentURLAndGarbage(t *testing.T) {
	store, objects, tn, _ := fixture(t)
	ctx := context.Background()
	scope := scopeOf(tn)
	got, err := store.Ingest(ctx, artifact.Create{ID: ids.New("art"), Scope: scope}, pending(artifact.KindDocument, "text/plain", []byte("kept")))
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	u, expires, err := store.ContentURL(ctx, scope, got.Artifact.ID)
	if err != nil || !strings.Contains(u, got.Artifact.SHA256) || expires.Before(time.Date(2026, 8, 20, 9, 10, 0, 0, time.UTC)) {
		t.Fatalf("ContentURL: %q %v %v", u, expires, err)
	}
	before := objects.Len()
	removed, err := store.CollectGarbage(ctx, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 100)
	if err != nil {
		t.Fatalf("CollectGarbage: %v", err)
	}
	if objects.Len() != before {
		t.Fatalf("collector removed %d referenced objects", before-objects.Len())
	}
	_ = removed
	if _, err := store.Get(ctx, scope, got.Artifact.ID); err != nil {
		t.Fatalf("artifact gone after gc: %v", err)
	}
}

// minimalPDF builds an uncompressed PDF with one page per string, each drawing
// its text in Helvetica. With no strings it builds one empty page.
func minimalPDF(pages ...string) []byte {
	if len(pages) == 0 {
		pages = []string{""}
	}
	var objs []string
	// 1: catalog, 2: pages, 3: font, then per page: page obj, content obj.
	kids := make([]string, len(pages))
	for i := range pages {
		kids[i] = fmt.Sprintf("%d 0 R", 4+2*i)
	}
	objs = append(objs,
		"<< /Type /Catalog /Pages 2 0 R >>",
		fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	)
	for i, text := range pages {
		content := ""
		if text != "" {
			content = fmt.Sprintf("BT /F1 12 Tf 72 700 Td (%s) Tj ET", text)
		}
		objs = append(objs,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", 5+2*i),
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		)
	}
	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return []byte(b.String())
}
