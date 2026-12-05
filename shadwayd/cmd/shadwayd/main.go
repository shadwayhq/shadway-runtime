// Command shadwayd runs the Shadway hosted control plane: the HTTP contract, the
// durable worker, or both, over the mandate core. It is the composition root that
// registers the vendor model drivers it ships (keeping their SDK dependencies out of
// every other package) and wires them into the service through app.Build.
//
//	shadwayd bootstrap-org --name X  create the first organization and keys
//	shadwayd trace --mandate mnd_…   print a mandate's full decision record (operator view)
//	shadwayd serve                   run the service in the configured mode (default)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/app"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/anthropic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/dashscope"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter"
)

// catalogTimeout bounds the one startup fetch of the router's model catalog. A
// deployment must not hang its boot on a vendor; on timeout the driver runs on
// the operator allowlist alone, which is still fail-closed.
const catalogTimeout = 10 * time.Second

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "shadwayd:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	command := "serve"
	if len(args) > 0 {
		command = args[0]
	}
	switch command {
	case "serve":
		return serve()
	case "bootstrap-org":
		return runBootstrapOrg(args[1:])
	case "trace":
		return runTrace(args[1:])
	case "resources":
		return runResources(args[1:])
	case "entitlements":
		return runEntitlements(args[1:])
	case "plans":
		return runPlans(args[1:])
	case "gc-blobs":
		return runGCBlobs(args[1:])
	case "people":
		return runPeople(args[1:])
	default:
		return fmt.Errorf("unknown command %q (want: serve, bootstrap-org, trace, resources, entitlements, plans, gc-blobs, people)", command)
	}
}

type bootstrapOutput struct {
	OrganizationID string `json:"organization_id"`
	TestAPIKey     string `json:"test_api_key"`
	LiveAPIKey     string `json:"live_api_key"`
}

// runBootstrapOrg creates the first tenant and its two administration
// credentials without exposing an unauthenticated network endpoint. It is an
// explicit operator action and prints the secrets once as JSON for capture by a
// password manager.
func runBootstrapOrg(args []string) error {
	flags := flag.NewFlagSet("bootstrap-org", flag.ContinueOnError)
	name := flags.String("name", "", "organization name")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("bootstrap-org: --name is required")
	}
	dsn := os.Getenv("SHADWAYD_APP_DATABASE_URL")
	if dsn == "" {
		return errors.New("bootstrap-org: SHADWAYD_APP_DATABASE_URL is required")
	}

	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("bootstrap-org: open store: %w", err)
	}
	defer store.Close()

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, *name, "2026-08-12", []byte(`{}`)); err != nil {
		return fmt.Errorf("bootstrap-org: create organization: %w", err)
	}
	identity := service.NewIdentity(store)
	testMode := false
	testKey, err := identity.CreateApiKey(ctx, "live", orgID, service.NewKey{
		Name: "Bootstrap test key", Livemode: &testMode,
	})
	if err != nil {
		return fmt.Errorf("bootstrap-org: create test key: %w", err)
	}
	liveMode := true
	liveKey, err := identity.CreateApiKey(ctx, "live", orgID, service.NewKey{
		Name: "Bootstrap live key", Livemode: &liveMode,
	})
	if err != nil {
		return fmt.Errorf("bootstrap-org: create live key: %w", err)
	}

	return json.NewEncoder(os.Stdout).Encode(bootstrapOutput{
		OrganizationID: orgID,
		TestAPIKey:     testKey.Secret,
		LiveAPIKey:     liveKey.Secret,
	})
}

// buildOpenRouter assembles the router driver from the operator's feature
// allowlist and a startup snapshot of the router's catalog. The two intersect
// inside the driver; here the composition root only decides that a failed
// catalog fetch degrades to the allowlist alone rather than failing the boot,
// and says so loudly, because "the router was unreachable at boot" is an
// operational fact worth a line in the log.
func buildOpenRouter(ctx context.Context, cfg config.Config, logger *slog.Logger) (*openrouter.Driver, error) {
	opts := []openrouter.Option{openrouter.WithAttribution(cfg.OpenRouterReferer, cfg.OpenRouterTitle)}
	if cfg.OpenRouterBaseURL != "" {
		opts = append(opts, openrouter.WithBaseURL(cfg.OpenRouterBaseURL))
	}
	if cfg.OpenRouterModelFeatures != nil {
		opts = append(opts, openrouter.WithModelFeatures(modelFeatures(cfg.OpenRouterModelFeatures)))
	}
	providerOrder, err := openrouter.ParseProviderOrder(cfg.OpenRouterProviderOrder)
	if err != nil {
		return nil, err
	}
	opts = append(opts, openrouter.WithProviderOrder(providerOrder))

	fetchCtx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	catalog, err := openrouter.LoadCatalog(fetchCtx, nil, cfg.OpenRouterBaseURL)
	switch {
	case err != nil && cfg.OpenRouterModelFeatures == nil:
		// Nothing discovered and nothing declared: the driver would refuse every
		// model. That is a boot the operator needs to know about.
		return nil, fmt.Errorf("catalog unavailable and SHADWAYD_OPENROUTER_MODEL_FEATURES unset: %w", err)
	case err != nil:
		logger.Warn("openrouter catalog unavailable; using the operator model allowlist alone", "error", err)
	default:
		opts = append(opts, openrouter.WithCatalog(catalog))
		logger.Info("loaded openrouter catalog", "models", len(catalog.Models()))
	}
	return openrouter.New(cfg.OpenRouterAPIKey, opts...)
}

// buildDashScope assembles the DashScope driver from the operator allowlist,
// which is its only feature source. The vendor's model list carries no
// capabilities, so it is fetched only to warn about allowlisted ids the
// endpoint does not serve — the kind of typo that would otherwise surface as
// a model_unavailable pause on the first mandate.
func buildDashScope(ctx context.Context, cfg config.Config, logger *slog.Logger) (*dashscope.Driver, error) {
	if cfg.DashScopeModelFeatures == nil {
		return nil, fmt.Errorf("SHADWAYD_DASHSCOPE_MODEL_FEATURES is required: the driver has no other feature source")
	}
	opts := []dashscope.Option{dashscope.WithModelFeatures(modelFeatures(cfg.DashScopeModelFeatures))}
	if cfg.DashScopeBaseURL != "" {
		opts = append(opts, dashscope.WithBaseURL(cfg.DashScopeBaseURL))
	}

	fetchCtx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	served, err := dashscope.ListModels(fetchCtx, nil, cfg.DashScopeBaseURL, cfg.DashScopeAPIKey)
	if err != nil {
		logger.Warn("dashscope model list unavailable; allowlist unchecked", "error", err)
	} else {
		known := make(map[string]bool, len(served))
		for _, id := range served {
			known[id] = true
		}
		for model := range cfg.DashScopeModelFeatures {
			if !known[model] {
				logger.Warn("dashscope allowlist names a model the endpoint does not list", "model", model)
			}
		}
	}
	return dashscope.New(cfg.DashScopeAPIKey, opts...)
}

// modelFeatures maps the config's feature names onto the port's vocabulary.
func modelFeatures(names map[string][]string) map[string][]modeldriver.Feature {
	features := make(map[string][]modeldriver.Feature, len(names))
	for model, list := range names {
		feats := make([]modeldriver.Feature, 0, len(list))
		for _, n := range list {
			feats = append(feats, modeldriver.Feature(n))
		}
		features[model] = feats
	}
	return features
}

// serve builds the service for the configured run mode, starts the worker (if any),
// serves the HTTP edge (if any), and drains both on an interrupt.
func serve() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	// In the live posture (the gcpkms key provider), prove the protected-data
	// isolation before serving: the app pool and the protected pool must be
	// separate roles, and the app role must be denied protected ciphertext. A
	// deployment that misconfigured this fails here with an actionable message
	// rather than silently exposing protected values to the application role. A
	// developer or single-owner database (the local provider) skips the probe,
	// where the two DSNs may legitimately be one role.
	if cfg.ProtectedKeyProvider == "gcpkms" {
		if err := protectedstore.VerifyIsolation(context.Background(), cfg.AppDatabaseURL, cfg.ProtectedDatabaseURL); err != nil {
			return err
		}
	}

	// The leak boundary. It wraps every vendor driver so a protected value never
	// leaves in a model request and a value echoed back by a compromised page
	// never becomes durable or a proposed action, and it is handed to app.Build,
	// which installs it on the store's durable sinks — one boundary over both the
	// model egress and every durable surface.
	//
	// It activates only when the protected plane is configured. Its shape patterns
	// (a Luhn-valid card, a dashed SSN) are heuristics that would false-positive on
	// legitimate content in a deployment not handling protected data, so a
	// deployment that has not opted in gets the no-op guard and no behavior change.
	// The registry of materialized fingerprints, which has no false positives, only
	// ever holds values once the broker discloses one, which cannot happen without
	// the protected store anyway.
	guard := protecteddata.NopGuard()
	if cfg.ProtectedDatabaseURL != "" {
		guard = protectedstore.NewGuard(nil)
		logger.Info("protected-data leak boundary active")
	}
	wrap := func(d modeldriver.Driver) modeldriver.Driver {
		return protectedstore.NewFirewallDriver(d, guard)
	}

	registry := modeldriver.NewRegistry()
	if cfg.AnthropicAPIKey != "" {
		driver, err := anthropic.New(cfg.AnthropicAPIKey)
		if err != nil {
			return fmt.Errorf("build anthropic driver: %w", err)
		}
		registry.Register("anthropic", wrap(driver))
		logger.Info("registered model driver", "vendor", "anthropic")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.OpenRouterAPIKey != "" {
		driver, err := buildOpenRouter(ctx, cfg, logger)
		if err != nil {
			return fmt.Errorf("build openrouter driver: %w", err)
		}
		registry.Register("openrouter", wrap(driver))
		logger.Info("registered model driver", "vendor", "openrouter")
	}
	if cfg.DashScopeAPIKey != "" {
		driver, err := buildDashScope(ctx, cfg, logger)
		if err != nil {
			return fmt.Errorf("build dashscope driver: %w", err)
		}
		registry.Register("dashscope", wrap(driver))
		logger.Info("registered model driver", "vendor", "dashscope")
	}

	application, err := app.Build(ctx, cfg, registry, guard, logger)
	if err != nil {
		return err
	}

	// One budget governs the whole graceful shutdown: the HTTP drain and every
	// background loop share cfg.DrainTimeout, and a hard cap guarantees the process
	// exits within it even if a drain hangs, so it stays inside Cloud Run's
	// SIGTERM-to-SIGKILL window. Whatever does not finish is resumed by DBOS
	// recovery on the next start. sync.Once keeps the graceful path and the
	// deferred safety net from running it twice.
	var srv *http.Server
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			sctx, cancel := context.WithTimeout(context.Background(), cfg.DrainTimeout)
			defer cancel()
			if srv != nil {
				// CloseStreams (registered below) ends open event streams so a
				// long-lived reader does not hold the drain to the deadline.
				if err := srv.Shutdown(sctx); err != nil {
					logger.Warn("http shutdown", "err", err)
				}
			}
			done := make(chan struct{})
			go func() {
				application.Stop(sctx)
				close(done)
			}()
			select {
			case <-done:
			case <-sctx.Done():
				logger.Warn("shutdown: drain budget exceeded, exiting; DBOS recovery will resume unfinished work")
			}
		})
	}
	defer shutdown()

	if err := application.Start(); err != nil {
		return err
	}

	// A worker-only process listens too, but its handler serves only /healthz
	// and /readyz so the platform can probe it.
	srv = &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           application.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Bound how long a slow client may take to send its whole request and how
		// long an idle keep-alive connection may sit, so a stalled or abandoned peer
		// cannot pin a connection indefinitely. WriteTimeout stays zero on purpose:
		// a fixed response deadline would kill the long-lived event streams, which
		// set their own per-frame write deadline instead.
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
	}
	srv.RegisterOnShutdown(application.CloseStreams)
	serveErr := make(chan error, 1)
	go func() {
		logger.Info("http listening", "addr", cfg.HTTPAddr, "mode", cfg.RunMode)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdown()
		return nil
	}
}
