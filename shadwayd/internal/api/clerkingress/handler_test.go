package clerkingress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

type verifier struct{}

func (verifier) VerifyWebhook(*http.Request, []byte) (sessionauth.WebhookEvent, error) {
	return sessionauth.WebhookEvent{ID: "msg_1", Type: "organization.updated", PayloadSHA256: []byte("digest")}, nil
}

type dedupeRecorder struct {
	seen    map[string]bool
	applied int
}

func (r *dedupeRecorder) RecordFederatedWebhookEvent(_ context.Context, _, id, _ string, _ []byte) (bool, error) {
	if r.seen[id] {
		return false, nil
	}
	r.seen[id] = true
	r.applied++
	return true, nil
}

func TestDuplicateDeliveryIsIdempotent(t *testing.T) {
	store := &dedupeRecorder{seen: map[string]bool{}}
	h := New(verifier{}, store)
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/ingress/clerk", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d", rec.Code)
		}
	}
	if store.applied != 1 {
		t.Fatalf("applied = %d, want 1", store.applied)
	}
}
