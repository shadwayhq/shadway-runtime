package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/docs"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/audit"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	// maxAuditResponseBytes bounds what is buffered to find a created
	// resource's id. Every audited response is far smaller; a larger one just
	// records a null target id rather than holding memory.
	maxAuditResponseBytes = 64 << 10
	// maxAuditUserAgentBytes keeps a hostile User-Agent from bloating rows.
	maxAuditUserAgentBytes = 512
	// auditWriteTimeout bounds the insert once the handler has finished. The
	// request context may already be near its deadline, and the change it
	// records has happened either way.
	auditWriteTimeout = 5 * time.Second
)

// AuditRecorder is the slice of storage the audit link needs.
type AuditRecorder interface {
	InsertAuditEvent(ctx context.Context, e storage.NewAuditEvent) error
}

// Audit records one audit row for every authenticated mutation that
// succeeds. It resolves the request to its contract operation and names it
// through the audit package's action table, so no handler has to remember to
// log itself.
//
// It sits inside Idempotency: a replayed response is served from the cache
// without reaching this link, so a retried change is recorded once. It writes
// after the handler returns because only then is success known; a failed
// write is logged, not surfaced, because the change already happened and
// failing the response would invite a retry of a completed mutation.
func Audit(rec AuditRecorder, logger *slog.Logger) Middleware {
	routes, err := audit.NewRoutes(docs.Spec())
	if err != nil {
		// The spec is embedded at build time, so this is a broken build, the same
		// condition the request validator panics on.
		panic("middleware: embedded OpenAPI document cannot be indexed for audit: " + err.Error())
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, authed := reqctx.PrincipalFrom(r.Context())
			if !authed || !isMutation(r.Method) {
				next.ServeHTTP(w, r)
				return
			}
			route, ok := routes.Match(r)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			entry, ok := audit.Lookup(route.OperationID)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}

			aw := &auditWriter{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(aw, r)
			if aw.status < 200 || aw.status > 299 {
				return
			}

			change := audit.Change{
				Action:      entry.Action,
				OperationID: route.OperationID,
				TargetType:  entry.TargetType,
				TargetID:    entry.TargetID(route, aw.body),
				RequestID:   reqctx.RequestID(r.Context()),
				Status:      aw.status,
				UserAgent:   auditUserAgent(r.UserAgent()),
			}
			// Same peer address the edge limiter keys on: forwarding headers are
			// caller-controlled, so they are not recorded as the source.
			if ip, err := netip.ParseAddr(clientIP(r)); err == nil {
				change.IP = ip.Unmap()
			}
			event, err := audit.NewEvent(principal, change)
			if err != nil {
				logger.ErrorContext(r.Context(), "audit: principal has no user or api key",
					slog.String("action", entry.Action), slog.String("request_id", change.RequestID))
				return
			}

			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), auditWriteTimeout)
			defer cancel()
			if err := rec.InsertAuditEvent(ctx, event); err != nil {
				logger.ErrorContext(ctx, "audit: record event",
					slog.String("action", entry.Action), slog.String("request_id", event.RequestID),
					slog.String("error", err.Error()))
			}
		})
	}
}

// auditWriter passes the response through while remembering its status and
// the first maxAuditResponseBytes of its body, which is read only for the
// target id and then dropped.
type auditWriter struct {
	http.ResponseWriter

	status      int
	wroteHeader bool
	body        []byte
}

func (a *auditWriter) WriteHeader(status int) {
	if !a.wroteHeader {
		a.status = status
		a.wroteHeader = true
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *auditWriter) Write(b []byte) (int, error) {
	a.wroteHeader = true
	if room := maxAuditResponseBytes - len(a.body); room > 0 {
		a.body = append(a.body, b[:min(room, len(b))]...)
	}
	return a.ResponseWriter.Write(b)
}

// Unwrap keeps http.NewResponseController working through the wrapper.
func (a *auditWriter) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// auditUserAgent bounds the header and keeps it valid UTF-8, which Postgres
// text requires; a cut mid-rune or a malformed header would fail the insert.
func auditUserAgent(ua string) string {
	if len(ua) > maxAuditUserAgentBytes {
		ua = ua[:maxAuditUserAgentBytes]
	}
	return strings.ToValidUTF8(ua, "")
}
