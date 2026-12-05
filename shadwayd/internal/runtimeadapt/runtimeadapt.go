// Package runtimeadapt binds the shadway runtime's injected ports to shadwayd's
// storage and public event stream. The runtime library knows how a task SURVIVES
// — the durable loop, replay, the gateway — but nothing about this control plane's
// database or its outbox; these adapters are the seam between the two.
//
// Three ports live here. Store rebuilds a task's signed authority from storage and
// re-verifies it before the loop trusts it. Controller reports a pause or cancel
// command the API wrote, read only at a wake boundary so it never races an in-flight
// step. WakeObserver projects the loop's lifecycle into the mandate's public status
// and emits the paired status_changed event in the same transaction as the move.
//
// The Recorder port is NOT here: storage.Recorder already implements it over the
// ledger. And the Executor port is deferred to Phase 9 — v1 wires the loop and
// reports its status, but capability execution (bound channels, real credentials)
// is not yet connected, so the grants this package reconstructs carry no credential
// reference. What runs today is create → sign → persist → loop → status; what the
// loop cannot yet do is act on the outside world.
package runtimeadapt
