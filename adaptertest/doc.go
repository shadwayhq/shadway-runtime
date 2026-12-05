// Package adaptertest is the conformance harness for application-owned durable
// adapters used by Shadway's runtime ports.
//
// The core repository intentionally does not own an application's schema or
// database. That boundary must not turn durability into an untested promise, so
// production adapters should run the relevant suite here against their real
// backing store. The suites exercise concurrent retries and reconstruct the
// adapter over the same store to catch adapter-instance-local dedupe
// masquerading as durable idempotency. Reopen callbacks in production tests
// must create a genuinely new adapter against the database; sharing an
// in-memory map would test only the harness, not crash durability.
//
// This follows the same model as package providertest: production code never
// imports this package; adapter test files do.
package adaptertest
