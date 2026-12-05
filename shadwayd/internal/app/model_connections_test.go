package app

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func TestCustomerOnlyVendorsNeverDispatchManagedRequests(t *testing.T) {
	registry := modeldriver.NewRegistry()
	cfg := config.Config{OpenRouterModelFeatures: map[string][]string{"approved-model": {"tools", "vision"}}}
	if err := enableCustomerModelVendors(cfg, registry); err != nil {
		t.Fatal(err)
	}
	if !registry.SupportsFeatures("openrouter/approved-model", modeldriver.FeatureTools, modeldriver.FeatureVision) {
		t.Fatal("customer-only adapter lost configured capabilities")
	}
	for _, vendor := range []string{"anthropic", "openrouter", "dashscope"} {
		driver, _, err := registry.Resolve(vendor + "/model")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := driver.Plan(context.Background(), modeldriver.Request{}); modeldriver.ClassOf(err) != modeldriver.ClassAuth {
			t.Fatalf("%s allowed managed dispatch: %v", vendor, err)
		}
	}
}
