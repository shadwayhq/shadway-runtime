package modeldriver

import (
	"context"
	"errors"
	"testing"
	"time"
)

type customerTestDriver struct {
	calls int
	err   error
}

func (d *customerTestDriver) Plan(context.Context, Request) (Completion, error) {
	d.calls++
	return Completion{Model: "model"}, d.err
}
func (d *customerTestDriver) SupportsFeature(string, Feature) bool { return true }

func TestCustomerCredentialSelectionNeverFallsBackOnFailure(t *testing.T) {
	managed := &customerTestDriver{}
	customer := &customerTestDriver{err: errors.New("bad customer key")}
	registry := NewRegistry()
	registry.Register("vendor", managed)
	selected := Driver(customer)
	var selectionErr error
	routed := SelectCredentials(registry, func(context.Context, string) (Driver, error) { return selected, selectionErr })
	driver, _, err := routed.Resolve("vendor/model")
	if err != nil {
		t.Fatal(err)
	}
	completion, err := driver.Plan(context.Background(), Request{})
	if err == nil || completion.Owner() != "customer" || managed.calls != 0 || customer.calls != 1 {
		t.Fatalf("unexpected customer failure: %+v %v", completion, err)
	}
	selectionErr = errors.New("revoked")
	if _, err := driver.Plan(context.Background(), Request{}); err == nil || managed.calls != 0 || customer.calls != 1 {
		t.Fatal("revoked credential dispatched")
	}
	selected = nil
	selectionErr = nil
	completion, err = driver.Plan(context.Background(), Request{})
	if err != nil || completion.Owner() != "shadway" || managed.calls != 1 {
		t.Fatal("unconfigured tenant did not retain managed credentials")
	}
}

func TestCredentialSelectionRetainsAdmissionAndFeatures(t *testing.T) {
	managed := &customerTestDriver{}
	registry := NewRegistry()
	registry.Register("vendor", managed)
	selections := 0
	routed := SelectCredentials(registry, func(context.Context, string) (Driver, error) { selections++; return nil, nil })
	routed = AdmitRegistry(routed, func(context.Context, Request) (time.Duration, string, error) {
		return time.Second, "capacity_exhausted", nil
	}, nil)
	if !routed.SupportsFeatures("vendor/model", FeatureVision, FeatureTools) {
		t.Fatal("wrapper discarded model capabilities")
	}
	driver, _, err := routed.Resolve("vendor/model")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := driver.Plan(context.Background(), Request{}); err == nil || selections != 0 || managed.calls != 0 {
		t.Fatal("admission denial reached credential selection or provider")
	}
}
