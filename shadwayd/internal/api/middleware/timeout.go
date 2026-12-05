package middleware

import (
	"context"
	"net/http"
	"time"
)

// Timeout puts a deadline on the request context. A handler that respects its
// context — every database call does — stops work and returns once the deadline
// passes, so one slow request cannot hold a connection forever.
//
// This sets a deadline rather than forcing a response, on purpose. Forcing one
// (as http.TimeoutHandler does) requires buffering the whole response, which
// would break the event stream's incremental flushing. The serving binary pairs
// this with the http.Server write timeout for a request that ignores its
// context entirely.
func Timeout(d time.Duration) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
