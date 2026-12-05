package middleware

import (
	"net/http"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// RequestID gives every request a fresh opaque id, puts it in the context for
// the rest of the chain, and echoes it in the Shadway-Request-Id response header
// the contract names. Setting it here, before anything else runs, means every
// response — a success from a handler or an error from the writer — carries it
// without each path having to remember. We always mint our own and never trust
// an id from the caller: the id must identify exactly one request in our logs,
// so its uniqueness cannot be left to a client.
func RequestID() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := ids.New("req")
			w.Header().Set("Shadway-Request-Id", id)
			next.ServeHTTP(w, r.WithContext(reqctx.WithRequestID(r.Context(), id)))
		})
	}
}
