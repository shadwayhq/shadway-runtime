// Package docs serves the human-facing API reference and the machine-readable
// contract that backs it. Both files are embedded, so the binary is
// self-contained: no filesystem layout or CDN-hosted spec at runtime.
//
// openapi.yaml here is a build-time copy of the canonical openapi/openapi.yaml.
// The copy exists only because go:embed cannot reach across the module boundary
// into a sibling directory. go:generate refreshes it and `make generate-check`
// fails the build if the copy drifts from the source, so the contract stays
// single-sourced.
package docs

//go:generate cp ../../../../openapi/openapi.yaml openapi.yaml

import (
	_ "embed"
	"net/http"
)

//go:embed docs.html
var reference []byte

//go:embed openapi.yaml
var spec []byte

// Spec returns an isolated copy of the embedded OpenAPI document for runtime
// request validation. Callers cannot mutate the bytes served by Handler.
func Spec() []byte { return append([]byte(nil), spec...) }

// Handler serves the reference page at basePath and the contract at
// basePath+"/openapi.yaml". Both are public: reading the docs must not require a
// key, so callers mount this outside the authenticating middleware chain.
//
// basePath is the mount prefix (for example "/docs"); it is matched exactly, so
// a trailing slash redirects to the canonical path.
func Handler(basePath string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+basePath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(reference)
	})
	mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		// The reference page fetches this by absolute path, and SDK toolchains
		// pull the same URL, so it lives at the root rather than under basePath.
		w.Header().Set("Content-Type", "application/yaml")
		w.Write(spec)
	})
	return mux
}
