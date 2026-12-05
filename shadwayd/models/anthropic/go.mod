module github.com/shadwayhq/shadway-runtime/shadwayd/models/anthropic

// The Anthropic model driver: one implementation of shadwayd's modeldriver.Driver
// port, isolated in its own module so the vendor transport never enters the
// service. Following the provider-module discipline, it speaks the Anthropic
// Messages API through a hand-written stdlib HTTP client rather than a vendor SDK —
// there is nothing to unwind if the vendor changes, and the module's only
// dependency is the port it implements.
go 1.26.0

toolchain go1.26.9

// Resolve the sibling shadwayd module (which exports the modeldriver port) and,
// transitively, the core, from on-disk source during the monorepo phase. go.work
// handles this for local development; the replaces keep GOWORK=off module-scoped
// builds working too.
replace github.com/shadwayhq/shadway-runtime/shadwayd => ../..

replace github.com/shadwayhq/shadway-runtime => ../../..

require github.com/shadwayhq/shadway-runtime/shadwayd v0.1.0

require github.com/shadwayhq/shadway-runtime v0.1.0 // indirect
