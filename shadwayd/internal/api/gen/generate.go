// Package gen holds the HTTP types and the server interface generated from the
// Shadway contract at openapi/openapi.yaml. Everything here is generated — do
// not edit it by hand; change the contract and rerun `go generate`.
//
// The event stream endpoint (streamMandateEvents) is deliberately left out of
// this generation. A long-lived stream does not fit the one-request/one-response
// shape the strict server is built around, so it is hand-written in the sse
// package instead. Excluding it here keeps its streaming response out of the
// strict interface, where it could not be served correctly.
package gen

//go:generate go tool oapi-codegen -config models.cfg.yaml ../../../../openapi/openapi.yaml
//go:generate go tool oapi-codegen -config server.cfg.yaml ../../../../openapi/openapi.yaml
