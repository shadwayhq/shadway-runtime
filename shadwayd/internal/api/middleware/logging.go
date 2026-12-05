package middleware

import (
	"log/slog"
	"net/http"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// Logging records one structured line per request after it completes: the
// request id, method, path, final status, and how long it took. It wraps the
// response writer to observe the status the handler (or an inner link) actually
// wrote, so a recovered 500 or an auth rejection is logged as what the caller
// received, not as what the route intended.
//
// It sits outside panic recovery in the chain so it still records the request
// even when an inner link ends it early. Persisting a row per request for the
// audit trail is a separate concern, layered in once the request is
// authenticated and the organization is known.
func Logging(logger *slog.Logger, clock shadway.Clock) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := newStatusRecorder(w)
			start := clock.Now()

			next.ServeHTTP(rec, r)

			logger.InfoContext(r.Context(), "request",
				slog.String("request_id", reqctx.RequestID(r.Context())),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Int("bytes", rec.bytes),
				slog.Duration("duration", clock.Now().Sub(start)),
			)
		})
	}
}
