package middleware

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// errFromPanic turns a recovered panic value into an error to carry as the
// internal cause. A panic can be any value; an error stays an error so its chain
// is preserved, anything else is rendered as text.
func errFromPanic(v any) error {
	if err, ok := v.(error); ok {
		return err
	}
	return fmt.Errorf("panic: %v", v)
}

// Recover turns a panic in any inner middleware or handler into a clean 500. A
// bug must never drop the connection or hang the caller; it must return the same
// well-formed error envelope as any other failure, carry the request id, and
// leave a logged stack for us to chase. It re-panics on the sentinel
// http.ErrAbortHandler, which is net/http's own way of intentionally aborting a
// response and must be allowed through.
func Recover(logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if v == http.ErrAbortHandler {
					panic(v)
				}
				logger.ErrorContext(r.Context(), "handler panicked",
					slog.String("request_id", reqctx.RequestID(r.Context())),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.Any("panic", v),
				)
				apierror.Write(w, r, apierror.Internal(errFromPanic(v)))
			}()
			next.ServeHTTP(w, r)
		})
	}
}
