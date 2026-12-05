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

// maxInboundBodyBytes bounds the inbound decision request before parsing.
const maxInboundBodyBytes = 1 << 20

// inboundDecider is the phone binding's inbound surface, narrowed for the handler.
type inboundDecider interface {
	VerifyInbound(ctx context.Context, hdr http.Header, body []byte, now time.Time) error
	DecideInbound(ctx context.Context, call phone.InboundCall) (phone.InboundDecision, error)
}

// phoneInboundHandler serves Retell's synchronous inbound-call decision hook at
// POST /ingress/phone/inbound. It verifies the delivery, resolves the receiving
// number to its agent, and answers within Retell's 10-second deadline with the
// pinned voice agent — or an empty decision, which rejects the call because
// imported numbers bind no inbound agent to fall back to (fail-closed).
type phoneInboundHandler struct {
	decider inboundDecider
	clock   shadway.Clock
	log     *slog.Logger
}

// newPhoneInboundHandler builds the handler, or returns nil when the phone
// provider is not configured (the route is then simply absent).
func newPhoneInboundHandler(g *providerGraph, clock shadway.Clock, logger *slog.Logger) http.Handler {
	b := g.phoneBinding()
	if b == nil {
		return nil
	}
	return &phoneInboundHandler{decider: b, clock: clock, log: logger}
}

func (h *phoneInboundHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := h.clock.Now()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxInboundBodyBytes+1))
	if err != nil || len(body) > maxInboundBodyBytes {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if err := h.decider.VerifyInbound(r.Context(), r.Header, body, now); err != nil {
		// An unprovisioned secret is transient (retry); a bad signature is permanent.
		if errors.Is(err, provider.ErrIngressNotReady) {
			http.Error(w, "ingress not ready", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	call, err := phone.ParseInboundCall(body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	decision, err := h.decider.DecideInbound(r.Context(), call)
	if err != nil {
		// A lookup failure must not silently accept the call; fail closed with a
		// retryable status so Retell disconnects rather than running an ungoverned agent.
		h.log.Error("phone: inbound decision failed", "to", call.ToNumber, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	resp, err := phone.EncodeInboundResponse(decision)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp)
}
