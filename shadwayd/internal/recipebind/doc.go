// Package recipebind runs published recipes: custom actions and automations
// built from a recipe graph.
//
// A firing runs as a durable operation of kind "recipe" on the operation
// runner, not inside the agent loop. The Driver walks the pinned revision's
// graph one step at a time. Reads, formulas, branches, checks, and loops run
// in process and are journaled in batches; every write is its own effect,
// proposed with the write step's declared effect and policy so the gateway
// judges the step rather than the recipe, claimed before dispatch, dispatched
// at most once through the connector, and settled in the effect ledger. A
// write whose outcome is unknown is verified, never blindly retried. Waits and
// questions to a person park the operation and free the runner slot.
//
// The journal is what makes a firing crash-safe. The walk is deterministic
// over recorded results, so a driver that takes over after a crash replays the
// journal and continues from the first step that has no record, and the
// effect claimed for a write stops a second dispatch of it.
//
// One generic Channel, bound once as the channel registry's fallback, places
// a firing for any custom capability: it resolves the revision the calling
// task's mandate pinned and records it with the firing's inputs.
package recipebind
