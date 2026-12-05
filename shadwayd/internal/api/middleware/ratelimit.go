package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// EdgeAdmitter is the authoritative edge decision the org limiter defers to: it
// charges the Postgres rate state for each of the request's scopes. The admission
// controller satisfies it. Kept as an interface so the middleware is testable
// without a database.
type EdgeAdmitter interface {
	AdmitEdge(ctx context.Context, req admission.Request) (admission.Decision, error)
}

// SoftEdgeConfig sizes the pre-auth in-process limiter. Burst is the depth a
// single client may spend at once; RefillPerSec is the sustained rate it recovers
// at; MaxKeys bounds memory.
type SoftEdgeConfig struct {
	Burst        float64
	RefillPerSec float64
	MaxKeys      int
}

// PreAuthLimit sheds obvious floods before authentication, keyed by client IP and
// route family. It is SOFT: an in-process token bucket that may over-admit behind
// several instances and never makes a contractual promise. It runs before auth,
// so it treats every caller alike and gives no signal about whether a key was
// valid. A rejected request gets the same rate_limited envelope and Retry-After a
// real limit would return.
func PreAuthLimit(cfg SoftEdgeConfig, now func() time.Time) Middleware {
	limiter := newSoftLimiter(cfg.Burst, cfg.RefillPerSec, cfg.MaxKeys, now)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := clientIP(r) + " " + routeFamily(r.URL.Path)
			if ok, retry := limiter.allow(key); !ok {
				writeRateLimited(w, r, retry)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// OrgLimit is the authoritative post-auth edge limit. It runs after Auth and
// before Idempotency, so the principal is set and no durable work has begun. It
// charges the org scope and the specific key's scope, so one key flooding trips
// its own cap while the org keeps headroom, and many keys together still cannot
// exceed the org cap. The edge never durably waits: a Defer becomes 429 plus
// Retry-After, the same as a Deny, because a caller retries rather than parks.
//
// It fails closed on a missing principal (a wiring error, not a caller condition)
// and fails open on a store error, logging it: a database blip must not take the
// whole API offline, and the soft limiter above still caps the worst floods.
// Plan admission failures fail closed because bypassing them would remove hard limits.
func OrgLimit(admit EdgeAdmitter, logger *slog.Logger, now func() time.Time) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := reqctx.PrincipalFrom(r.Context())
			if !ok {
				apierror.Write(w, r, apierror.New(apierror.CodeAuthenticationRequired,
					"The request is not authenticated."))
				return
			}

			req := admission.Request{
				OrgID: p.OrgID, Mode: p.Mode, Plane: admission.PlaneEdge, Resource: "api",
				Scopes: []admission.Scope{
					{Kind: admission.ScopeOrg, ID: p.OrgID},
					{Kind: admission.ScopeAPIKey, ID: edgeCredentialID(p)},
				},
				Units: routeWeight(r.Method, r.URL.Path),
				Now:   now(),
			}
			dec, err := admit.AdmitEdge(r.Context(), req)
			if err != nil {
				if errors.Is(err, admission.ErrPlanAdmissionUnavailable) {
					apierror.Write(w, r, apierror.Internal(err).WithRetryAfter(time.Second))
					return
				}
				// Fail open: the authoritative limit is unavailable, but staying up
				// matters more than a perfect edge cap, and the soft limiter still runs.
				logger.WarnContext(r.Context(), "edge admission unavailable, allowing request",
					"request_id", reqctx.RequestID(r.Context()), "error", err)
				next.ServeHTTP(w, r)
				return
			}
			if dec.Verdict != admission.VerdictAllow {
				writeRateLimited(w, r, dec.RetryAt.Sub(now()))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// writeRateLimited returns the contract's rate_limited envelope with Retry-After
// set when a positive wait is known. A non-positive wait means "retry now", so it
// omits the header rather than advertise a zero.
func writeRateLimited(w http.ResponseWriter, r *http.Request, retry time.Duration) {
	err := apierror.New(apierror.CodeRateLimited, "Too many requests. Slow down and retry.")
	if retry > 0 {
		err = err.WithRetryAfter(retry)
	}
	apierror.Write(w, r, err)
}

// routeFamily collapses a path to a coarse family for soft keying: the first two
// path segments, so /v1/mandates/{id}/events keys the same as /v1/mandates. It
// never carries an id, so a client cannot inflate its key space by varying ids.
func routeFamily(path string) string {
	segs := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 3)
	switch len(segs) {
	case 0:
		return "/"
	case 1:
		return "/" + segs[0]
	default:
		return "/" + segs[0] + "/" + segs[1]
	}
}

// routeWeight is the internal cost of a request, so an expensive family draws
// down a limit faster than a cheap one without exposing per-route limits. A write
// costs more than a read; everything else is one.
func routeWeight(method, path string) int64 {
	_ = path
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return 2
	default:
		return 1
	}
}

// clientIP is the transport peer's address for soft keying. Forwarding headers
// are attacker-controlled unless a particular reverse proxy is explicitly
// trusted, so this generic edge never uses them as an authority boundary.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func edgeCredentialID(p reqctx.Principal) string {
	if p.CredentialID != "" {
		return p.CredentialID
	}
	return p.APIKeyID
}
