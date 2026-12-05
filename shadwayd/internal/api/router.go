// Package api assembles the service's HTTP handler: it mounts the operations
// generated from the contract, points every error path at the one error writer,
// and wraps the whole thing in the middleware chain. It is the seam between the
// generated server and the hand-written handlers, middleware, and error catalog.
package api

import (
	"net/http"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/docs"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/middleware"
)

// docsBasePath is where the API reference page is served. The contract it renders
// is served at /openapi.yaml. Both bypass the auth chain: reading the docs, and
// pulling the spec into an SDK toolchain, must not require an API key.
const docsBasePath = "/docs"

// NewHandler builds the complete HTTP handler. si implements every contract
// operation; chain is the middleware applied around all of them.
//
// All three of the generated server's error paths are routed to the same
// catalog writer, so a malformed parameter, a bad JSON body, and a failure
// returned from a handler each produce the identical error envelope:
//   - parameter binding errors, raised by the router before a handler runs;
//   - body decoding errors, raised by the strict layer before a handler runs;
//   - errors returned from a handler, raised after it runs.
//
// The first two are the caller's malformed request (they default to 400); the
// last defaults to an internal 500 unless the handler returned one of our typed
// errors, which carries its own status.
func NewHandler(si gen.StrictServerInterface, chain middleware.Middleware) http.Handler {
	strict := gen.NewStrictHandlerWithOptions(si, nil, gen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  apierror.WriteRequestError,
		ResponseErrorHandlerFunc: apierror.Write,
	})
	router := gen.HandlerWithOptions(strict, gen.StdHTTPServerOptions{
		BaseRouter:       http.NewServeMux(),
		ErrorHandlerFunc: apierror.WriteRequestError,
	})
	validated := validateRequests(router)

	// The API surface runs through the middleware chain; the docs and the spec
	// do not. An outer mux routes the two public doc paths to the docs handler
	// and everything else to the authenticated API. The method-and-path patterns
	// outrank the "/" catch-all, so only GETs to those exact paths bypass auth.
	mux := http.NewServeMux()
	reference := docs.Handler(docsBasePath)
	mux.Handle("GET "+docsBasePath, reference)
	mux.Handle("GET /openapi.yaml", reference)
	mux.Handle("/", chain(validated))
	return mux
}
