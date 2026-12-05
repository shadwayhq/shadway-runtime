// Package shadwayd is the root of the Shadway hosted control plane.
//
// The service is a standalone composition root over the Shadway runtime. It
// owns everything the runtime deliberately does not: the public REST surface
// generated from openapi/openapi.yaml, multi-tenant persistence, the public
// event outbox and its SSE and webhook fan-out, and the translation between the
// public product ontology (organizations, agents, mandates, approvals, events)
// and the runtime's execution primitives (tasks, signed mandates, the gateway,
// the durable agent loop).
//
// The layering is deliberate and one-directional:
//
//	OpenAPI / SDK  →  HTTP / services  →  Shadway domain  →  execution adapter
//	→  DBOS (separate system DB)  →  capability providers  →  outside world
//
// DBOS knows how execution survives; shadwayd knows what the work means. The
// two never share a transaction, so reconciliation — not distributed atomicity
// — is how the service stays consistent across its three fault domains.
//
//go:generate sqlc generate
package shadwayd
