// Package ingresshttp is the HTTP edge for inbound provider webhooks. It sits on
// the outer mux beside /healthz — provider-facing, not part of the tenant
// contract — and turns one POST /ingress/{provider} into a routed task wake-up:
// pick the provider's translator, verify-and-parse the delivery, and hand the
// result to the SDK ingress router. Authentication is the delivery's own
// signature (checked inside the translator), so no bearer auth applies here.
package ingresshttp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
)

// maxBodyBytes bounds an inbound webhook body before translation. It is the
// largest ceiling any provider needs (a long call's transcript, which the phone
// vendor sends twice with word timings); each translator enforces its own
// tighter limit as defense in depth.
const maxBodyBytes = 4 << 20
const maxIngressPeerBuckets = 4096

// Deps are the edge's collaborators. Router is the SDK ingress pipeline;
// Translators maps a provider name (the {provider} path segment) to its ingress
// translator, built from the bound descriptors.
type Deps struct {
	Router      *ingress.Router
	Translators map[string]provider.Translator
	Clock       shadway.Clock
	Logger      *slog.Logger

	// ProviderRPS caps deliveries per second per provider, a soft shield against a
	// vendor redelivery storm. Zero disables it.
	ProviderRPS int

	// Inbox, when set, holds each verified delivery for a worker to route and
	// the edge answers as soon as it is held, instead of routing inline. An
	// event the inbox cannot hold (ErrNotHeld) is routed inline as before.
	// Nil routes every delivery inline.
	Inbox Inbox
}

// Inbox holds a verified event for asynchronous routing. Accept returns an
// error wrapping ErrNotHeld when the event cannot be held and must be routed
// inline; any other error is a transient failure to hold it.
type Inbox interface {
	Accept(ctx context.Context, ev ingress.RawEvent) error
}

// ErrNotHeld is what an Inbox returns, wrapped, for an event it cannot hold.
var ErrNotHeld = errors.New("ingresshttp: event cannot be held")

// handler serves POST /ingress/{provider}.
type handler struct {
	router      *ingress.Router
	translators map[string]provider.Translator
	clock       shadway.Clock
	log         *slog.Logger
	limiter     *providerLimiter
	edgeLimiter *providerLimiter
	inbox       Inbox
}

// New returns the ingress HTTP handler. Router, Translators, Clock, and Logger
// are required.
func New(d Deps) (http.Handler, error) {
	switch {
	case d.Router == nil:
		return nil, errors.New("ingresshttp: Router is required")
	case d.Translators == nil:
		return nil, errors.New("ingresshttp: Translators is required")
	case d.Clock == nil:
		return nil, errors.New("ingresshttp: Clock is required")
	case d.Logger == nil:
		return nil, errors.New("ingresshttp: Logger is required")
	}
	return &handler{
		router: d.Router, translators: d.Translators, clock: d.Clock, log: d.Logger, inbox: d.Inbox,
		limiter:     newProviderLimiter(d.ProviderRPS, d.Clock.Now),
		edgeLimiter: newProviderLimiter(d.ProviderRPS, d.Clock.Now, maxIngressPeerBuckets),
	}, nil
}

// ServeHTTP maps one delivery to a status. The status split is the retry contract
// with the vendor: a permanent fault (unknown provider, bad signature, malformed
// or oversized body) is 4xx so the vendor stops; a transient one (ingress not yet
// provisioned, storage failure, an event already being processed) is 5xx/503 so
// the vendor redelivers; an authentic-but-unrouted or successfully-handled
// delivery is 200.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	providerName := r.PathValue("provider")
	translator, ok := h.translators[providerName]
	if !ok {
		http.Error(w, "unknown provider", http.StatusNotFound)
		return
	}

	// The unauthenticated shield is keyed by the transport peer, never by provider.
	// A bad actor therefore cannot spend the real provider's shared delivery budget.
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	if !h.edgeLimiter.allow(peer) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "ingress rate limited", http.StatusServiceUnavailable)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		// An oversized or unreadable body cannot be judged and will not improve on
		// retry: permanent.
		h.log.Warn("ingress: read body", "provider", providerName, "err", err)
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ev, routed, err := translator.Translate(r.Context(), r.Header, body, h.clock.Now())
	if err != nil {
		if errors.Is(err, provider.ErrIngressNotReady) {
			h.log.Warn("ingress: not ready", "provider", providerName, "err", err)
			http.Error(w, "ingress not ready", http.StatusServiceUnavailable)
			return
		}
		// Bad signature, malformed body, stale timestamp: no retry can fix it.
		h.log.Warn("ingress: reject delivery", "provider", providerName, "err", err)
		http.Error(w, "delivery rejected", http.StatusBadRequest)
		return
	}
	// Only an authenticated provider delivery may consume the provider-wide storm
	// budget. A shed authentic delivery receives 503 and will be redelivered.
	if !h.limiter.allow(providerName) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "ingress rate limited", http.StatusServiceUnavailable)
		return
	}
	if !routed {
		// Authentic, but not an occurrence we route (engagement, in-flight
		// lifecycle): acknowledge and drop.
		w.WriteHeader(http.StatusOK)
		return
	}

	if h.inbox != nil {
		err := h.inbox.Accept(r.Context(), ev)
		switch {
		case err == nil:
			// Held durably: from here the inbox retries routing, not the vendor.
			w.WriteHeader(http.StatusOK)
			return
		case !errors.Is(err, ErrNotHeld):
			h.log.Error("ingress: hold delivery", "provider", providerName, "event", ev.ProviderEventID, "err", err)
			http.Error(w, "ingress temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		// Not holdable: route it inline below.
	}

	disposition, err := h.router.Route(r.Context(), ev)
	if err != nil {
		// Storage/infra failure, or another delivery holds the lease: retryable.
		level := slog.LevelError
		if errors.Is(err, ingress.ErrEventInProgress) {
			level = slog.LevelInfo
		}
		h.log.Log(r.Context(), level, "ingress: route", "provider", providerName, "event", ev.ProviderEventID, "err", err)
		http.Error(w, "ingress temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	h.log.Info("ingress: handled", "provider", providerName, "event", ev.ProviderEventID, "disposition", string(disposition))
	w.WriteHeader(http.StatusOK)
}
