package modeldriver

import (
	"context"
	"slices"
)

// Error codes for calls a workspace's model policy refuses.
const (
	CodeModelNotAllowed     = "model_not_allowed"
	CodeCustomerKeyRequired = "customer_key_required"
)

// PolicyDecision is what a [PolicyCheck] allows for one call.
type PolicyDecision struct {
	// CustomerOnly forbids managed credentials for the call, even if the
	// customer's connection disappears between the check and the call.
	CustomerOnly bool
	// Allows reports whether a bare vendor model id may serve the call. It
	// filters [Request.FallbackModels] so a fallback cannot route around an
	// allowlist. Nil allows every model.
	Allows func(model string) bool
}

// PolicyCheck decides whether the tenant on ctx may call vendor's bare model
// id. An error refuses the call and is returned to the caller unchanged, so
// the composition root owns the tenant lookup and its failure mode.
type PolicyCheck func(ctx context.Context, vendor, model string) (PolicyDecision, error)

// NewPolicyError builds the non-retriable error for a refused call. Retrying
// cannot help: an admin has to change the policy or connect a key.
func NewPolicyError(code string) *Error {
	class, message := ClassPermission, "This workspace's model policy does not allow this model."
	if code == CodeCustomerKeyRequired {
		class, message = ClassAuth, "This workspace only uses its own model keys, and none is connected for this vendor."
	}
	return &Error{Vendor: "model_policy", Class: class, Code: code, Message: message}
}

type policyDriver struct {
	vendor string
	inner  Driver
	check  PolicyCheck
}

var (
	_ Driver          = policyDriver{}
	_ FeatureReporter = policyDriver{}
)

// EnforcePolicy returns a registry whose every driver runs check before the
// call. Wrap it outside [SelectCredentials] so a refused call never selects or
// decrypts a credential. It covers agents written before a policy change,
// which the agent write path can no longer catch. A nil check returns inner.
func EnforcePolicy(inner *Registry, check PolicyCheck) *Registry {
	if check == nil {
		return inner
	}
	wrapped := NewRegistry()
	for vendor, d := range inner.drivers {
		wrapped.Register(vendor, policyDriver{vendor: vendor, inner: d, check: check})
	}
	return wrapped
}

func (d policyDriver) Plan(ctx context.Context, req Request) (Completion, error) {
	decision, err := d.check(ctx, d.vendor, req.Model)
	if err != nil {
		return Completion{}, err
	}
	if decision.Allows != nil && len(req.FallbackModels) > 0 {
		req.FallbackModels = slices.DeleteFunc(slices.Clone(req.FallbackModels), func(m string) bool { return !decision.Allows(m) })
	}
	if decision.CustomerOnly {
		ctx = context.WithValue(ctx, customerOnlyKey{}, true)
	}
	return d.inner.Plan(ctx, req)
}

func (d policyDriver) SupportsFeature(model string, feature Feature) bool {
	reporter, ok := d.inner.(FeatureReporter)
	return ok && reporter.SupportsFeature(model, feature)
}

// customerOnlyKey marks a call whose policy forbids managed credentials. It is
// set only by policyDriver and read only by credentialDriver.
type customerOnlyKey struct{}

func customerOnly(ctx context.Context) bool {
	only, _ := ctx.Value(customerOnlyKey{}).(bool)
	return only
}
