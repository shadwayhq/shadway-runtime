package conformance

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Commitments and evidence are read-only on the public API: the runtime's
// semantic layer writes them as a mandate works. These tests seed rows through
// storage — the same write path the runtime uses — and prove the public read
// contract over them: projection of the internal lifecycle, pagination, status
// filtering, tenant/mode scoping, and that no internal field ever reaches the
// wire.

// seedSemanticMandate creates a mandate through the public API and returns its
// id plus the actor that created it, for use as commitment created_by.
func (h *harness) seedSemanticMandate(t *testing.T) (mandateID, actorID string) {
	t.Helper()
	agentID := h.seedGrantableAgent(t)
	resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent":     agentID,
		"objective": "get quotes from two suppliers",
		"authority": map[string]any{"capabilities": []string{"email.send"}},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed mandate: status %d (body: %s)", resp.StatusCode, body)
	}
	var mandate struct {
		Id        string `json:"id"`
		CreatedBy string `json:"created_by"`
	}
	h.decode(body, &mandate)
	if mandate.Id == "" || mandate.CreatedBy == "" {
		t.Fatalf("seed mandate returned id %q created_by %q", mandate.Id, mandate.CreatedBy)
	}
	return mandate.Id, mandate.CreatedBy
}

func TestCommitmentReadsConform(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	mandateID, actorID := h.seedSemanticMandate(t)

	base := time.Date(2026, 8, 18, 9, 0, 0, 0, time.UTC)
	seed := []struct {
		status     string
		resolution string
	}{
		{status: "offered"},
		{status: "discharged", resolution: "fulfilled"},
		{status: "breached"},
	}
	seeded := make([]string, len(seed))
	for i, st := range seed {
		id := ids.New("cmt")
		if err := h.store.CreateCommitment(ctx, storage.NewCommitment{
			ID: id, OrgID: h.orgID, Mode: "test", MandateID: mandateID,
			Direction: "received", Description: "Acme will send a revised proposal.",
			Status: st.status, Resolution: st.resolution, CreatedBy: actorID,
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
			UpdatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("seed commitment %d: %v", i, err)
		}
		seeded[i] = id
	}

	t.Run("get projects the internal lifecycle", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/commitments/"+seeded[0], h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var c struct {
			Object  string `json:"object"`
			Status  string `json:"status"`
			Mandate string `json:"mandate"`
		}
		h.decode(body, &c)
		if c.Object != "commitment" || c.Mandate != mandateID {
			t.Errorf("commitment = %+v, want object=commitment on %s", c, mandateID)
		}
		// The row is internally "offered"; the public read must say "active",
		// and the internal word must not appear anywhere in the payload.
		if c.Status != "active" {
			t.Errorf("status = %q, want active", c.Status)
		}
		if bytes.Contains(body, []byte("offered")) {
			t.Errorf("body leaks the internal status: %s", body)
		}
	})

	t.Run("list pages newest first", func(t *testing.T) {
		resp, body := h.call(http.MethodGet,
			"/v1/mandates/"+mandateID+"/commitments?limit=2", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var list struct {
			Data []struct {
				Id string `json:"id"`
			} `json:"data"`
			HasMore    bool    `json:"has_more"`
			NextCursor *string `json:"next_cursor"`
		}
		h.decode(body, &list)
		if len(list.Data) != 2 || !list.HasMore || list.NextCursor == nil {
			t.Fatalf("first page = %+v, want 2 rows and a cursor", list)
		}
		if list.Data[0].Id != seeded[2] || list.Data[1].Id != seeded[1] {
			t.Errorf("page order = %s, %s; want %s, %s", list.Data[0].Id, list.Data[1].Id, seeded[2], seeded[1])
		}

		resp, body = h.call(http.MethodGet,
			"/v1/mandates/"+mandateID+"/commitments?limit=2&after="+*list.NextCursor, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("second page status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		h.decode(body, &list)
		if len(list.Data) != 1 || list.HasMore || list.Data[0].Id != seeded[0] {
			t.Errorf("second page = %+v, want just %s and no more", list, seeded[0])
		}
	})

	t.Run("status filter is over the public status", func(t *testing.T) {
		resp, body := h.call(http.MethodGet,
			"/v1/mandates/"+mandateID+"/commitments?status=active&status=fulfilled", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var list struct {
			Data []struct {
				Status string `json:"status"`
			} `json:"data"`
		}
		h.decode(body, &list)
		// offered → active and discharged/fulfilled → fulfilled match; breached must not.
		if len(list.Data) != 2 {
			t.Fatalf("filtered rows = %d, want 2 (body: %s)", len(list.Data), body)
		}
	})

	t.Run("invalid cursor is rejected", func(t *testing.T) {
		resp, body := h.call(http.MethodGet,
			"/v1/mandates/"+mandateID+"/commitments?after=not-a-cursor", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		assertErrorCode(t, body, "invalid_parameter")
	})

	t.Run("mode isolation", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/commitments/"+seeded[0], h.liveSecret, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("live-mode get status = %d, want 404 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		assertErrorCode(t, body, "resource_missing")

		resp, body = h.call(http.MethodGet, "/v1/mandates/"+mandateID+"/commitments", h.liveSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("live-mode list status = %d (body: %s)", resp.StatusCode, body)
		}
		var list struct {
			Data []any `json:"data"`
		}
		h.decode(body, &list)
		if len(list.Data) != 0 {
			t.Errorf("live-mode list sees %d test-mode rows", len(list.Data))
		}
	})

	t.Run("unknown id is not found", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/commitments/cmt_00000000000000000000000000", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		assertErrorCode(t, body, "resource_missing")
	})
}

func TestEvidenceReadsConform(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	mandateID, _ := h.seedSemanticMandate(t)

	base := time.Date(2026, 8, 18, 9, 30, 0, 0, time.UTC)
	size := int64(184220)
	sha := "7c222fb2927d828af22f592134e8932480637c0d4c64d0a3fa8f0b1f7c8896f7"
	contentRef := "blob://internal/evidence/1"
	cited := h.seedArtifact(t, mandateID, base)
	page := 2
	fullID, bareID := ids.New("evd"), ids.New("evd")
	for i, e := range []storage.Evidence{
		{
			ID: fullID, OrgID: h.orgID, Mode: "test", MandateID: mandateID,
			Type: "document", Title: "Acme revised proposal", ContentType: "application/pdf",
			SizeBytes: &size, SHA256: &sha, Source: "email message msg_8472",
			ContentRef: &contentRef, ProducedBy: "ingress", CreatedAt: base,
			ArtifactID: cited.ID, Locator: artifact.Locator{ArtifactID: cited.ID, Page: &page, CharStart: 10, CharEnd: 40},
			Excerpt: "not required to repay", CreatedBy: "resolver",
			Quality: epistemic.Quality{
				SourceClass: epistemic.SourceSignedAgreement, Authenticity: epistemic.AuthenticityVerifiedOrigin,
				Directness: epistemic.DirectnessPrimary,
			},
			Classification: artifact.ClassificationConfidential,
		},
		{
			ID: bareID, OrgID: h.orgID, Mode: "test", MandateID: mandateID,
			Type: "recording", Title: "Call with Acme", ProducedBy: "execution",
			CreatedAt:  base.Add(time.Minute),
			ArtifactID: cited.ID, Locator: artifact.Locator{WholeDocument: true},
		},
	} {
		if err := h.store.CreateEvidence(ctx, e); err != nil {
			t.Fatalf("seed evidence %d: %v", i, err)
		}
	}

	t.Run("get returns metadata, never content internals", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/evidence/"+fullID, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var e struct {
			Object    string  `json:"object"`
			Type      string  `json:"type"`
			SizeBytes *int64  `json:"size_bytes"`
			Sha256    *string `json:"sha256"`
			AccessUrl *string `json:"access_url"`
		}
		h.decode(body, &e)
		if e.Object != "evidence" || e.Type != "document" {
			t.Errorf("evidence = %+v", e)
		}
		if e.SizeBytes == nil || *e.SizeBytes != size || e.Sha256 == nil || *e.Sha256 != sha {
			t.Errorf("size/hash = %v/%v, want %d/%s", e.SizeBytes, e.Sha256, size, sha)
		}
		// No managed content storage yet: the caller cannot access content, so
		// access_url is null — and the internal storage location never leaks.
		if e.AccessUrl != nil {
			t.Errorf("access_url = %q, want null", *e.AccessUrl)
		}
		if bytes.Contains(body, []byte("content_ref")) || bytes.Contains(body, []byte(contentRef)) {
			t.Errorf("body leaks the internal content reference: %s", body)
		}
	})

	t.Run("nullable fields are null, not absent", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/evidence/"+bareID, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
		}
		// assertConforms checks the contract's required-with-null shape.
		h.assertConforms(resp, body)
	})

	t.Run("list pages newest first", func(t *testing.T) {
		resp, body := h.call(http.MethodGet,
			"/v1/mandates/"+mandateID+"/evidence?limit=1", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var list struct {
			Data []struct {
				Id string `json:"id"`
			} `json:"data"`
			HasMore    bool    `json:"has_more"`
			NextCursor *string `json:"next_cursor"`
		}
		h.decode(body, &list)
		if len(list.Data) != 1 || list.Data[0].Id != bareID || !list.HasMore || list.NextCursor == nil {
			t.Fatalf("first page = %+v, want just %s with a cursor", list, bareID)
		}

		resp, body = h.call(http.MethodGet,
			"/v1/mandates/"+mandateID+"/evidence?after="+*list.NextCursor, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("second page status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		h.decode(body, &list)
		if len(list.Data) != 1 || list.Data[0].Id != fullID || list.HasMore {
			t.Errorf("second page = %+v, want just %s and no more", list, fullID)
		}
	})

	t.Run("invalid cursor is rejected", func(t *testing.T) {
		resp, body := h.call(http.MethodGet,
			"/v1/mandates/"+mandateID+"/evidence?after=@@@", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		assertErrorCode(t, body, "invalid_parameter")
	})

	t.Run("mode isolation", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/evidence/"+fullID, h.liveSecret, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("live-mode get status = %d, want 404 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		assertErrorCode(t, body, "resource_missing")
	})
}
