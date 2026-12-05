module github.com/shadwayhq/shadway-runtime/shadwayd/billing/stripe

// The Stripe collector: shadwayd's billing.Payments port over the official
// stripe-go SDK, isolated in its own module so the vendor SDK never enters
// the service module.
go 1.26.0

toolchain go1.26.9

// Resolve the sibling shadwayd module (which exports the billing port) from
// on-disk source. go.work handles this for local development; the replaces keep
// GOWORK=off module-scoped builds working too.
replace github.com/shadwayhq/shadway-runtime/shadwayd => ../..

replace github.com/shadwayhq/shadway-runtime => ../../..

require (
	github.com/shadwayhq/shadway-runtime/shadwayd v0.1.0
	github.com/stripe/stripe-go/v86 v86.4.2
)
