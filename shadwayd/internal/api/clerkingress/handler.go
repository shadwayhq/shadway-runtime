package clerkingress

import (
	"context"
	"io"
	"net/http"

	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

type recorder interface {
	RecordFederatedWebhookEvent(context.Context, string, string, string, []byte) (bool, error)
}

func New(verifier sessionauth.WebhookVerifier, store recorder) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		event, err := verifier.VerifyWebhook(r, body)
		if err != nil {
			http.Error(w, "invalid signature", http.StatusBadRequest)
			return
		}
		if _, err := store.RecordFederatedWebhookEvent(r.Context(), "clerk", event.ID, event.Type, event.PayloadSHA256); err != nil {
			http.Error(w, "webhook unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
