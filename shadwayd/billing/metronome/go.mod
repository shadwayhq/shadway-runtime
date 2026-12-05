module github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome

// The Metronome ledger: shadwayd's billing.Ledger port over the official
// metronome-go SDK, isolated in its own module so the vendor SDK never enters
// the service module.
go 1.26.0

toolchain go1.26.9

// Resolve the sibling shadwayd module (which exports the billing port) from
// on-disk source. go.work handles this for local development; the replaces keep
// GOWORK=off module-scoped builds working too.
replace github.com/shadwayhq/shadway-runtime/shadwayd => ../..

replace github.com/shadwayhq/shadway-runtime => ../../..

require (
	github.com/Metronome-Industries/metronome-go/v3 v3.12.1
	github.com/shadwayhq/shadway-runtime/shadwayd v0.1.0
)

require (
	github.com/tidwall/gjson v1.18.0 // indirect
	github.com/tidwall/match v1.1.1 // indirect
	github.com/tidwall/pretty v1.2.1 // indirect
	github.com/tidwall/sjson v1.2.5 // indirect
)
