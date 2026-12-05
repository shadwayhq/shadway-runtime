module github.com/shadwayhq/shadway-runtime/shadwayd/models/dashscope

// The DashScope model driver: shadwayd's modeldriver.Driver port over Alibaba
// Cloud Model Studio's OpenAI-compatible endpoint, which serves the Qwen family
// (and others) first-party. Isolated in its own module so the vendor transport
// never enters the service; it speaks the wire contract through the port's
// shared OpenAI-chat encoding and the standard library, never a vendor SDK.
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
