package conformance

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// seedArtifact inserts a ready blob and an artifact for it in the harness's
// organization, so evidence rows have something to cite and the artifact
// reads have something to return.
func (h *harness) seedArtifact(t *testing.T, mandateID string, createdAt time.Time) artifact.Artifact {
	t.Helper()
	ctx := context.Background()
	sha := "7c222fb2927d828af22f592134e8932480637c0d4c64d0a3fa8f0b1f7c8896f7"
	blob, err := h.store.UpsertBlob(ctx, storage.Blob{
		ID: ids.New("blb"), OrgID: h.orgID, SHA256: sha, SizeBytes: 184220,
		ObjectKey: "orgs/" + h.orgID + "/blobs/sha256/" + sha, CreatedAt: createdAt,
	})
	if err != nil {
		t.Fatalf("seed blob: %v", err)
	}
	a := artifact.Artifact{
		ID: ids.New("art"), OrgID: h.orgID, Mode: "test", MandateID: mandateID,
		Kind: artifact.KindEmailAttachment, MediaType: "application/pdf", Filename: "Acme revised proposal.pdf",
		SizeBytes: 184220, SHA256: sha, BlobID: blob.ID,
		Source: artifact.Source{
			SourceInstanceID: "src_test", ExternalID: ids.New("ext"), URI: "gmail://message/msg_8472",
			RetrievedAt: createdAt, Security: artifact.SourceSecurity{Classification: artifact.ClassificationConfidential},
		},
		State: artifact.StateReady, CreatedAt: createdAt,
	}
	if err := h.store.InsertArtifact(ctx, a, "op:seed"); err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	stored, err := h.store.GetArtifact(ctx, a.ID, h.orgID, "test")
	if err != nil {
		t.Fatalf("read back artifact: %v", err)
	}
	return stored
}

// TestArtifactReadsConform proves the artifact reads match the contract and
// never expose the blob id or object key.
func TestArtifactReadsConform(t *testing.T) {
	h := newHarness(t)
	mandateID, _ := h.seedSemanticMandate(t)
	base := time.Date(2026, 8, 18, 9, 30, 0, 0, time.UTC)
	a := h.seedArtifact(t, mandateID, base)
	h.seedArtifact(t, mandateID, base.Add(time.Minute))

	t.Run("get", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/artifacts/"+a.ID, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var got struct {
			Object string `json:"object"`
			Kind   string `json:"kind"`
			State  string `json:"state"`
			Source struct {
				Classification string `json:"classification"`
			} `json:"source"`
		}
		h.decode(body, &got)
		if got.Object != "artifact" || got.Kind != "email_attachment" || got.State != "ready" || got.Source.Classification != "confidential" {
			t.Errorf("artifact = %+v", got)
		}
		for _, leak := range []string{a.BlobID, "object_key", "blob_id"} {
			if bytes.Contains(body, []byte(leak)) {
				t.Errorf("body leaks %q: %s", leak, body)
			}
		}
	})

	t.Run("list pages newest first", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/mandates/"+mandateID+"/artifacts?limit=1", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var page struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
			HasMore bool `json:"has_more"`
		}
		h.decode(body, &page)
		if len(page.Data) != 1 || page.Data[0].ID == a.ID || !page.HasMore {
			t.Errorf("page = %+v; want the newer artifact first with more to follow", page)
		}
	})

	t.Run("content redirects when a store is configured", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/artifacts/"+a.ID+"/content", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("status = %d, want 302 (body: %s)", resp.StatusCode, body)
		}
		if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Location") == "" {
			t.Errorf("headers = %v", resp.Header)
		}
	})

	t.Run("another tenant cannot read it", func(t *testing.T) {
		other := newHarness(t)
		resp, body := other.call(http.MethodGet, "/v1/artifacts/"+a.ID, other.testSecret, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})
}
