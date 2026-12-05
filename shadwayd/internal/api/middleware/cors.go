package middleware

import (
	"net/http"
	"strings"
)

// Cross-origin policy for the dashboard, which calls the API from the browser
// with a Clerk session token. Only headers carry credentials, never cookies,
// so the policy allows no credentials: a page on an allowed origin still has
// to hold a token to do anything.
const (
	corsAllowMethods  = "GET, POST, PUT, PATCH, DELETE"
	corsAllowHeaders  = "Authorization, Content-Type, Idempotency-Key, Shadway-Version, Last-Event-ID, Shadway-Mode"
	corsExposeHeaders = "Shadway-Request-Id, Retry-After, Idempotent-Replayed, Shadway-Version, Shadway-Mode"
	// corsMaxAge lets a browser reuse a preflight for ten minutes instead of
	// sending one before every request.
	corsMaxAge = "600"
)

// CORS answers preflights and marks responses readable by the exact origins
// listed, on /v1/* only; the ingress, health, and admission routes are not
// browser-facing. It runs outermost, before auth, so a preflight (which never
// carries the token) is answered without one, and so an error response, a 401
// included, still carries the header the browser needs to read it. With no
// origins it is a pass-through.
func CORS(origins []string) Middleware {
	allowed := make(map[string]bool, len(origins))
	for _, o := range origins {
		allowed[o] = true
	}
	return func(next http.Handler) http.Handler {
		if len(allowed) == 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/v1/") {
				next.ServeHTTP(w, r)
				return
			}
			header := w.Header()
			// The answer depends on the Origin header, so a shared cache must
			// not serve one origin's response to another.
			header.Add("Vary", "Origin")
			origin := r.Header.Get("Origin")
			preflight := r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
			if !allowed[origin] {
				if preflight {
					// No allow headers: the browser refuses the real request.
					w.WriteHeader(http.StatusNoContent)
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			header.Set("Access-Control-Allow-Origin", origin)
			if preflight {
				header.Add("Vary", "Access-Control-Request-Method")
				header.Add("Vary", "Access-Control-Request-Headers")
				header.Set("Access-Control-Allow-Methods", corsAllowMethods)
				header.Set("Access-Control-Allow-Headers", corsAllowHeaders)
				header.Set("Access-Control-Max-Age", corsMaxAge)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			header.Set("Access-Control-Expose-Headers", corsExposeHeaders)
			next.ServeHTTP(w, r)
		})
	}
}
