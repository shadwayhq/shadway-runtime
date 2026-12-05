module github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter

// The OpenRouter model driver: shadwayd's modeldriver.Driver port over the
// OpenRouter chat-completions API, isolated in its own module so the vendor
// transport never enters the service. Like the Anthropic driver it speaks the
// wire contract through a hand-written stdlib HTTP client rather than a vendor
// SDK, so the module's only dependency is the port it implements.
//
// OpenRouter is a router, not a model: one API key reaches many vendors' models
// and the router picks the upstream provider per call. The driver's job is to
// carry that faithfully — which model actually served, through which provider,
// at what cost — never to decide which model should reason. That decision stays
// above the registry.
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
