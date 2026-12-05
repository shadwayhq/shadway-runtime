package modeldriver

import (
	"context"
	"time"
)

// AdmitFunc is the compute-admission decision for one model call, supplied by the
// composition root so this package stays free of the admission machinery. It reads
// whatever identity the caller put on the context and returns one of three
// outcomes: admit (empty code, nil error); a transient limit (a non-empty code and
// a retryAfter), which the decorator surfaces as a retriable rate-limited Error the
// existing inference backoff already honors; or a hard failure (a non-nil error),
// returned as-is.
type AdmitFunc func(ctx context.Context, req Request) (retryAfter time.Duration, code string, err error)

// ObserveFunc reports the outcome of a vendor call the decorator actually forwarded,
// so a circuit breaker in the composition root can trip on a run of vendor rate
// limits or outages and reset on a clean call. err is the driver's return, nil on
// success. It observes only calls that reached the vendor: a call the admit check
// deferred never happened, so it is not reported. The package stays free of the
// breaker machinery, exactly as it stays free of the admission machinery.
type ObserveFunc func(ctx context.Context, req Request, err error)

// admitDriver wraps a vendor driver with a compute-admission check before the model
// call and an outcome report after it. It is transparent when admission admits, so
// the planner, the resolvers, the verifier, and the browser reasoner are all covered
// without a call-site change. Both seams are optional.
type admitDriver struct {
	inner   Driver
	admit   AdmitFunc
	observe ObserveFunc
}

// Plan admits the call, delegates, then reports the outcome. A deferred call becomes
// a ClassRateLimited Error carrying the retry hint, indistinguishable to the caller
// from a vendor rate limit, so no new handling is needed: the driver's own backoff
// waits and retries. A deferred call never reaches the vendor and is not observed.
func (d admitDriver) Plan(ctx context.Context, req Request) (Completion, error) {
	if err := d.checkAdmission(ctx, req); err != nil {
		return Completion{}, err
	}
	comp, err := d.inner.Plan(ctx, req)
	if d.observe != nil {
		d.observe(ctx, req, err)
	}
	return comp, err
}

// AdmitRegistry returns a registry whose every driver runs the compute-admission
// check before its vendor call and reports the outcome after. It wraps the drivers
// registered on inner at the moment it is called, so register all drivers first,
// then wrap once. A nil admit and a nil observe return inner unchanged, so a
// deployment that wants neither pays nothing.
func AdmitRegistry(inner *Registry, admit AdmitFunc, observe ObserveFunc) *Registry {
	if admit == nil && observe == nil {
		return inner
	}
	wrapped := NewRegistry()
	for vendor, d := range inner.drivers {
		wrapped.Register(vendor, admitDriver{inner: d, admit: admit, observe: observe})
	}
	return wrapped
}

// SupportsFeature preserves feature checks through admission decoration.
func (d admitDriver) SupportsFeature(model string, feature Feature) bool {
	reporter, ok := d.inner.(FeatureReporter)
	return ok && reporter.SupportsFeature(model, feature)
}

func (d admitDriver) checkAdmission(ctx context.Context, req Request) error {
	if d.admit != nil {
		retryAfter, code, err := d.admit(ctx, req)
		if err != nil {
			return err
		}
		if code != "" {
			return &Error{
				Vendor: "admission", Class: ClassRateLimited, Code: code,
				Message: "compute admission deferred the call", RetryAfter: retryAfter,
			}
		}
	}
	return nil
}
