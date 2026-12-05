// Package middleware is the chain every HTTP request passes through before it
// reaches a handler. Each middleware does one thing and wraps the next, so the
// order they are composed in is the order they run. The chain is assembled once,
// at the composition root; this package only defines the links.
//
// Outermost to innermost, the foundational links are: request id (so everything
// after it can be tied to one request), request logging (so the final status and
// duration are recorded even when an inner link ends the request), panic
// recovery (so a bug becomes a clean 500, not a dropped connection), and a
// request timeout. Authentication, versioning, and idempotency are added after
// these.
package middleware

import "net/http"

// Middleware wraps an http.Handler with one concern and returns the wrapped
// handler. This is the standard net/http shape, so these links compose with any
// other middleware written to the same signature.
type Middleware func(http.Handler) http.Handler

// Chain composes middlewares into one, applied outermost-first: Chain(a, b, c)
// runs a, then b, then c, then the handler. Reversing the application order here
// means the caller lists links in the order they execute, which is how anyone
// reading the composition root expects to read them.
func Chain(middlewares ...Middleware) Middleware {
	return func(next http.Handler) http.Handler {
		for i := len(middlewares) - 1; i >= 0; i-- {
			next = middlewares[i](next)
		}
		return next
	}
}

// statusRecorder wraps a ResponseWriter to remember the status code and byte
// count the handler produced, which the logging link needs after the handler
// returns. net/http writes 200 implicitly on the first Write with no explicit
// WriteHeader, so we record that same default.
//
// It exposes Unwrap so http.NewResponseController can still reach the underlying
// writer's Flush and deadline methods — without this, wrapping the writer would
// silently disable streaming and the event stream could not flush.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int
	wroteHeader bool
}

func newStatusRecorder(w http.ResponseWriter) *statusRecorder {
	return &statusRecorder{ResponseWriter: w, status: http.StatusOK}
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.wroteHeader {
		return
	}
	r.status = status
	r.wroteHeader = true
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// Unwrap lets http.NewResponseController find the real writer beneath us, so
// Flush and SetWriteDeadline keep working through the wrapper.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
