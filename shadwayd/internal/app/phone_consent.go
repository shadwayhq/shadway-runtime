package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
)

// consentRecorder is the phone binding's consent surface, narrowed for the
// handler.
type consentRecorder interface {
	VerifyConsent(ctx context.Context, hdr http.Header, body []byte, now time.Time) error
	RecordConsent(ctx context.Context, c phone.RecordConsent, now time.Time) error
}

// phoneConsentHandler serves Retell's shadway_record_consent custom function at
// POST /ingress/phone/consent: the voice agent reports the person's answer to
// "may I record this call?" the moment it is given. The answer is recorded
// right away rather than read back from the transcript, so a "no" holds even if
// the call drops before the next transcript update.
type phoneConsentHandler struct {
	recorder consentRecorder
	clock    shadway.Clock
	log      *slog.Logger
}

// newPhoneConsentHandler builds the handler, or returns nil when the phone
// provider is not configured.
func newPhoneConsentHandler(g *providerGraph, clock shadway.Clock, logger *slog.Logger) http.Handler {
	b := g.phoneBinding()
	if b == nil {
		return nil
	}
	return &phoneConsentHandler{recorder: b, clock: clock, log: logger}
}

func (h *phoneConsentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := h.clock.Now()
	// Retell posts the whole call object, transcript included, with every
	// function call, so consent shares the other phone functions' limit; a
	// tighter one refused the answer on long calls.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxActionBodyBytes+1))
	if err != nil || len(body) > maxActionBodyBytes {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := h.recorder.VerifyConsent(r.Context(), r.Header, body, now); err != nil {
		if errors.Is(err, provider.ErrIngressNotReady) {
			http.Error(w, "ingress not ready", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	consent, err := phone.ParseRecordConsent(body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := h.recorder.RecordConsent(r.Context(), consent, now); err != nil {
		h.log.Error("phone: record consent", "call", consent.CallID, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"result":"ok"}`))
}
