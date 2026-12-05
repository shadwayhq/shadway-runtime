package app

import (
	"context"
	"encoding/base64"
	"errors"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelcatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelconnections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelpolicy"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/anthropic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/dashscope"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter"
)

func newModelConnections(cfg config.Config, store *storage.Store, guard protecteddata.Guard) (*modelconnections.Service, error) {
	key, err := base64.StdEncoding.DecodeString(cfg.WebhookMasterKey)
	if err != nil {
		return nil, err
	}
	return modelconnections.New(store, key, func(vendor, key string) (modeldriver.Driver, error) {
		var driver modeldriver.Driver
		var err error
		// These constructors use configured official adapter endpoints only. Tenant
		// requests cannot supply URLs, redirects, headers or alternate transports.
		switch vendor {
		case "anthropic":
			driver, err = anthropic.New(key)
		case "openrouter":
			driver, err = openrouter.New(key)
		case "dashscope":
			driver, err = dashscope.New(key)
		default:
			return nil, errors.New("unsupported customer model vendor")
		}
		if err != nil {
			return nil, err
		}
		return protectedstore.NewFirewallDriver(driver, guard), nil
	})
}

// newModelPolicies builds the model policy service over the catalog derived
// from the Metronome rate card, the same document that prices managed usage.
func newModelPolicies(store *storage.Store, managedVendors []string) (*modelpolicy.Service, error) {
	catalog, err := modelcatalog.Parse(metronome.StandardCatalog)
	if err != nil {
		return nil, err
	}
	return modelpolicy.New(modelpolicy.Config{Store: store, Catalog: catalog, ManagedVendors: managedVendors})
}

// An adapter may be available to customer keys even when the deployment has no
// managed key. The placeholder reports configured features but can never send a
// request. Credential routing replaces it only after an authenticated lookup.
type customerOnlyDriver struct{ features modeldriver.Driver }

func (d customerOnlyDriver) Plan(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	return modeldriver.Completion{}, &modeldriver.Error{Class: modeldriver.ClassAuth, Code: "model_connection_required", Message: "A customer model connection is required for this vendor."}
}
func (d customerOnlyDriver) SupportsFeature(model string, feature modeldriver.Feature) bool {
	reporter, ok := d.features.(modeldriver.FeatureReporter)
	return ok && reporter.SupportsFeature(model, feature)
}

// managedModelVendors lists the vendors the deployment holds its own key for.
// Call it before enableCustomerModelVendors: afterwards every vendor resolves,
// and the unmanaged ones only to the customerOnlyDriver placeholder.
func managedModelVendors(registry *modeldriver.Registry) []string {
	var managed []string
	for _, vendor := range customerModelVendors {
		if registry.Supports(vendor + "/configuration-probe") {
			managed = append(managed, vendor)
		}
	}
	return managed
}

// customerModelVendors are the vendors a workspace can connect its own key for.
var customerModelVendors = []string{"anthropic", "openrouter", "dashscope"}

func enableCustomerModelVendors(cfg config.Config, registry *modeldriver.Registry) error {
	for _, vendor := range customerModelVendors {
		if registry.Supports(vendor + "/configuration-probe") {
			continue
		}
		var driver modeldriver.Driver
		var err error
		switch vendor {
		case "anthropic":
			driver, err = anthropic.New("never-dispatched")
		case "openrouter":
			driver, err = openrouter.New("never-dispatched", openrouter.WithModelFeatures(connectionFeatures(cfg.OpenRouterModelFeatures)))
		case "dashscope":
			driver, err = dashscope.New("never-dispatched", dashscope.WithModelFeatures(connectionFeatures(cfg.DashScopeModelFeatures)))
		}
		if err != nil {
			return err
		}
		registry.Register(vendor, customerOnlyDriver{features: driver})
	}
	return nil
}

func connectionFeatures(configured map[string][]string) map[string][]modeldriver.Feature {
	result := make(map[string][]modeldriver.Feature, len(configured))
	for model, features := range configured {
		for _, feature := range features {
			result[model] = append(result[model], modeldriver.Feature(feature))
		}
	}
	return result
}
