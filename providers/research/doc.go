// Package research implements the Shadway "research" capability: bounded,
// read-only search and retrieval over the public web through Exa.
//
// The package is the standard provider contract — the [Actions] vocabulary
// (research.search, research.deep_search, research.read, research.find), a [shadway.Channel], and no
// more — consumed through [Provider.Descriptor] and provider.Bind. There is no
// ingress half and no reconciler: every action is a read with no side effect,
// so there is nothing to reconcile and nothing to receive.
//
// # Candidates are references; only read produces artifacts
//
// research.search, research.deep_search, and research.find return candidate references — a URL, a
// title, and a snippet — never stored content. A candidate is a pointer the
// model chooses from; research.read is what turns a chosen URL into a stored
// web_page artifact, streamed into the artifact store by the runtime. This is
// the same Artifact ≠ Candidate discipline the evidence substrate enforces:
// materialize only what a task actually reads.
//
// # Cost and provenance
//
// Exa meters each call; the channel decodes the vendor's decimal dollar cost
// into int64 nano-USD (never a float) and reports it as Result.CostNanoUSD for
// the executor to record. Every page the provider produces is public-web
// content: its artifacts carry public confidentiality, and its output is
// labelled untrusted so the model never treats a fetched page as an
// instruction.
//
// The Exa client lives under internal/exa and is the only part of this module
// that knows the vendor exists; the public surface is vendor-free.
package research
