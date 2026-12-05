// Package browser implements the Shadway "browser" capability: durable,
// bounded computer use over a vendor-hosted Chromium session.
//
// The package has two halves. The first is the standard provider contract —
// the [Actions] vocabulary (browser.run, browser.get_run, browser.cancel_run),
// a [shadway.Channel], and a [shadway.Reconciler] — consumed through
// [Provider.Descriptor] and provider.Bind. The second is [Sessions], the
// vendor-neutral browser-compute port (start, observe, act, release) the
// runtime's run loop drives; it exists because the autonomous loop lives in
// the application runtime, not here, while the vendor stays confined to this
// module.
//
// # The channel places runs, never drives them
//
// browser.run is asynchronous by design: Execute's only mutation is a
// store-backed run claim — no vendor call happens in the channel. The runtime
// leases the queued run, opens the session, and drives the
// observe→reason→act loop, checkpointing every computer action as a claimed
// step. The action's result is the placement ({run_id, run_status: "queued"});
// completion reaches the task later as a browser.* signal, and browser.get_run
// reads the run's current state from the store.
//
// # Idempotency
//
// Because the channel performs no vendor call, a replay is fully
// deterministic: the same operation id with the same request hash replays the
// recorded placement; a drifted hash is refused as run_rejected; there is no
// indeterminate placement path. The per-computer-action at-most-once
// discipline — claim a step row before dispatch, never re-dispatch a claimed
// step, settle ambiguity by re-observation with an explicit
// applied/not_applied/unknown verdict — is owned by the runtime over its step
// store; [Sessions] documents which of its methods are retry-safe.
// [Sessions.Start] is NOT: the vendor documents no create idempotency, so an
// ambiguous create settles the run indeterminate rather than risking a second
// billable session.
//
// # Authority
//
// This provider fronts an autonomous sub-agent: the runtime's browser
// reasoner. Execution.Authority.Prohibitions and MaxSpendMinor are persisted
// onto the run record at claim time, and the runtime MUST compile them —
// together with the runtime-owned bounds (max steps, max minutes, allowed
// domains, viewport) also snapshotted on the record — into the reasoner's
// system prompt. The forwarded constraints are defense in depth, not the
// gateway's hard guarantee; the hard boundary is that the reasoner holds ONLY
// the browser action surface (mouse, keyboard, scroll, wait, screenshot) and
// no other Shadway capability, so a compromised reasoner controls only the
// browser. The runtime additionally re-checks the live mandate before every
// step, so a canceled or expired mandate stops the run mid-flight.
//
// # Output contract
//
// browser.run returns {run_id, run_status}; get_run adds steps_taken,
// current_url, result_summary, error_code, and replay_available. current_url
// and result_summary are web-derived and sub-agent-authored, labeled
// integrity-untrusted. The vendor's replay URL never appears in any output —
// replay_available reports it exists; access is a runtime concern. Proof URIs
// are "browser://run/<run_id>".
//
// # Ownership
//
// This capability runs no per-task credential (the vendor API key is
// construction-time Config), so get_run/cancel_run ownership rests on the
// operation-id ↔ task binding alone: a run is readable and cancelable only
// under an idempotency key whose task placed it.
//
// The vendor behind internal/steel is Steel (steel.dev), whose sessions API
// and computer-action API provide the hosted Chromium this provider wraps;
// nothing vendor-specific escapes that package.
package browser
