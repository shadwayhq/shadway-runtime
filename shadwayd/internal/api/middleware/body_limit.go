package middleware

import (
	"net/http"
	"strings"
)

const defaultJSONBodyLimit int64 = 1 << 20

// RequestBodyLimit bounds bytes before any decoder or validator reads them.
// Artifact multipart uploads use their configured disk-spooled ceiling; every
// other request is capped at 1 MiB to prevent unbounded JSON allocation.
func RequestBodyLimit(artifactMaxBytes int64) Middleware {
	if artifactMaxBytes <= 0 {
		artifactMaxBytes = 100 << 20
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limit := defaultJSONBodyLimit
			if strings.HasPrefix(r.URL.Path, "/v1/mandates/") && strings.HasSuffix(r.URL.Path, "/artifacts") && isMultipart(r.Header.Get("Content-Type")) {
				// The configured ceiling applies to the file, while multipart framing
				// and the small metadata fields consume a little additional space.
				limit = artifactMaxBytes + defaultJSONBodyLimit
			}
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}
