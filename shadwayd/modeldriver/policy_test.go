package modeldriver

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type recordingDriver struct {
	calls     int
	fallbacks []string
}

func (d *recordingDriver) Plan(_ context.Context, req Request) (Completion, error) {
	d.calls++
	d.fallbacks = req.FallbackModels
	return Completion{}, nil
}

// policyStack composes the decorators the way the app does: the policy runs
// first, then credential selection, then the vendor.
func policyStack(t *testing.T, check PolicyCheck, selector CredentialSelector) (Driver, *recordingDriver) {
	t.Helper()
	managed := &recordingDriver{}
	registry := NewRegistry()
	registry.Register("vendor", managed)
	registry = EnforcePolicy(SelectCredentials(registry, selector), check)
	driver, _, err := registry.Resolve("vendor/model")
	if err != nil {
		t.Fatal(err)
	}
	return driver, managed
}

func noCustomerKey(context.Context, string) (Driver, error) { return nil, nil }

func TestEnforcePolicyRefusesDisallowedModel(t *testing.T) {
	selections := 0
	driver, managed := policyStack(t, func(_ context.Context, vendor, model string) (PolicyDecision, error) {
		if vendor != "vendor" || model != "model" {
			t.Fatalf("check got %s/%s", vendor, model)
		}
		return PolicyDecision{}, NewPolicyError(CodeModelNotAllowed)
	}, func(context.Context, string) (Driver, error) { selections++; return nil, nil })
	_, err := driver.Plan(context.Background(), Request{Model: "model"})
	var policyErr *Error
	if !errors.As(err, &policyErr) || policyErr.Code != CodeModelNotAllowed || policyErr.Class.Retriable() {
		t.Fatalf("err = %v, want a non-retriable model_not_allowed", err)
	}
	if selections != 0 || managed.calls != 0 {
		t.Fatal("a refused model reached credential selection or the vendor")
	}
}

// The check saw a connection, but it was revoked before selection. The
// customer-only decision must still keep the call off the managed key.
func TestEnforcePolicyCustomerOnlyNeverReachesManaged(t *testing.T) {
	driver, managed := policyStack(t, func(context.Context, string, string) (PolicyDecision, error) {
		return PolicyDecision{CustomerOnly: true}, nil
	}, noCustomerKey)
	_, err := driver.Plan(context.Background(), Request{Model: "model"})
	var policyErr *Error
	if !errors.As(err, &policyErr) || policyErr.Code != CodeCustomerKeyRequired || policyErr.Class != ClassAuth {
		t.Fatalf("err = %v, want customer_key_required", err)
	}
	if managed.calls != 0 {
		t.Fatal("customer-keys-only call used the managed key")
	}
}

func TestEnforcePolicyCustomerOnlyUsesTheCustomerKey(t *testing.T) {
	customer := &recordingDriver{}
	driver, managed := policyStack(t, func(context.Context, string, string) (PolicyDecision, error) {
		return PolicyDecision{CustomerOnly: true}, nil
	}, func(context.Context, string) (Driver, error) { return customer, nil })
	completion, err := driver.Plan(context.Background(), Request{Model: "model"})
	if err != nil || completion.Owner() != "customer" || customer.calls != 1 || managed.calls != 0 {
		t.Fatalf("completion=%+v err=%v customer=%d managed=%d", completion, err, customer.calls, managed.calls)
	}
}

func TestEnforcePolicyAllowsAndFiltersFallbacks(t *testing.T) {
	driver, managed := policyStack(t, func(context.Context, string, string) (PolicyDecision, error) {
		return PolicyDecision{Allows: func(m string) bool { return m != "blocked" }}, nil
	}, noCustomerKey)
	fallbacks := []string{"ok", "blocked", "also-ok"}
	if _, err := driver.Plan(context.Background(), Request{Model: "model", FallbackModels: fallbacks}); err != nil {
		t.Fatal(err)
	}
	if managed.calls != 1 || !slices.Equal(managed.fallbacks, []string{"ok", "also-ok"}) {
		t.Fatalf("calls=%d fallbacks=%v", managed.calls, managed.fallbacks)
	}
	if !slices.Equal(fallbacks, []string{"ok", "blocked", "also-ok"}) {
		t.Fatal("the caller's fallback slice was modified")
	}
}

// A check that cannot read the policy refuses the call with its own error.
func TestEnforcePolicyLookupFailureFailsClosed(t *testing.T) {
	lookup := errors.New("database unavailable")
	driver, managed := policyStack(t, func(context.Context, string, string) (PolicyDecision, error) {
		return PolicyDecision{}, lookup
	}, noCustomerKey)
	if _, err := driver.Plan(context.Background(), Request{Model: "model"}); !errors.Is(err, lookup) {
		t.Fatalf("err = %v, want the lookup failure", err)
	}
	if managed.calls != 0 {
		t.Fatal("a failed policy lookup reached the vendor")
	}
}

func TestEnforcePolicyKeepsFeatures(t *testing.T) {
	registry := NewRegistry()
	registry.Register("vendor", &customerTestDriver{})
	wrapped := EnforcePolicy(registry, func(context.Context, string, string) (PolicyDecision, error) { return PolicyDecision{}, nil })
	if !wrapped.SupportsFeatures("vendor/model", FeatureVision, FeatureTools) {
		t.Fatal("policy wrapper discarded model capabilities")
	}
	if EnforcePolicy(registry, nil) != registry {
		t.Fatal("a nil check must leave the registry unwrapped")
	}
}
