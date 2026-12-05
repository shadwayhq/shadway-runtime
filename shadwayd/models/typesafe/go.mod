module github.com/shadwayhq/shadway-runtime/shadwayd/models/typesafe

// The decision-model judge: one implementation of the core's shadway.Judge port
// over a typed-question HTTP API, isolated in its own module so the vendor
// transport never enters the service. Like the other model modules it speaks the
// API through a hand-written stdlib HTTP client rather than a vendor SDK, and its
// only dependencies are the port it implements and the modeldriver error classes
// the service's circuit breaker already understands.
go 1.26.0

toolchain go1.26.9

// Resolve the sibling shadwayd module and the core from on-disk source during the
// monorepo phase; go.work does the same for local development.
replace github.com/shadwayhq/shadway-runtime/shadwayd => ../..

replace github.com/shadwayhq/shadway-runtime => ../../..

require (
	github.com/shadwayhq/shadway-runtime v0.1.0
	github.com/shadwayhq/shadway-runtime/shadwayd v0.1.0
)
