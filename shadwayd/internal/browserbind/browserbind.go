// Package browserbind binds the browser provider to shadwayd: the store
// adapter behind the provider's run claim, the deployment configuration, and
// (in runner.go) the durable loop that drives leased runs against the
// provider's Sessions surface. The vendor never appears here — it is confined
// to the provider's internal packages.
package browserbind

import (
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// Default runner pacing, overridable for tests.
const (
	defaultSweepInterval = 5 * time.Second
	defaultLeaseTTL      = time.Minute
)

// Config is the deployment material the browser binding needs — project-level,
// set once at startup, never per task.
type Config struct {
	SteelAPIKey  string
	SteelBaseURL string

	// DefaultModel is the browser reasoning model used when an agent's
	// capability_config pins none. Qualified ("anthropic/...").
	DefaultModel string

	// MaxSteps / MaxMinutes bound every run; zero selects the provider
	// defaults.
	MaxSteps   int
	MaxMinutes int
	// SessionMinutes is the vendor plan's limit on one browser session.
	SessionMinutes int

	// AdvisoryDomains restricts where runs may browse. Named advisory because
	// its strength is a deployment property: with the egress proxy wired it is
	// enforcement below the browser; without, it is the runner's
	// after-the-fact host check only.
	AdvisoryDomains []string

	// Concurrency caps simultaneously driven runs per worker process.
	Concurrency int
	// PerOrgCap caps one tenant's in-flight runs (0 = uncapped); the composition
	// root sets it from the entitlement catalog.
	PerOrgCap int

	// SweepInterval and LeaseTTL pace the runner; zero selects defaults.
	SweepInterval time.Duration
	LeaseTTL      time.Duration

	// DriverURL and DriverToken reach the browserd sidecar. Set, runs act on
	// element refs through it; empty, they act on screenshot coordinates.
	DriverURL   string
	DriverToken string
}

// Deps are the binding's collaborators for its channel half. The runner's
// extra collaborators (models, signals, task guard) arrive in NewRunner —
// they are built later in the composition sequence.
type Deps struct {
	Store  *storage.Store
	Clock  shadway.Clock
	Config Config
}

// Binding is the assembled browser provider over the app's run store.
type Binding struct {
	provider *browser.Provider
	store    *storage.Store
	clock    shadway.Clock
	cfg      Config
}

// New assembles the browser binding's channel half.
func New(d Deps) (*Binding, error) {
	if d.Store == nil {
		return nil, fmt.Errorf("browserbind: Store is required")
	}
	if d.Clock == nil {
		return nil, fmt.Errorf("browserbind: Clock is required")
	}
	cfg := d.Config
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultSweepInterval
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	p, err := browser.New(browser.Config{
		APIKey:         cfg.SteelAPIKey,
		BaseURL:        cfg.SteelBaseURL,
		MaxSteps:       cfg.MaxSteps,
		MaxMinutes:     cfg.MaxMinutes,
		SessionMinutes: cfg.SessionMinutes,
		AllowedDomains: cfg.AdvisoryDomains,
		Store:          &runStore{store: d.Store, defaultModel: cfg.DefaultModel},
		Clock:          d.Clock,
		Driver:         browser.DriverConfig{URL: cfg.DriverURL, Token: cfg.DriverToken},
	})
	if err != nil {
		return nil, fmt.Errorf("browserbind: build provider: %w", err)
	}
	return &Binding{provider: p, store: d.Store, clock: d.Clock, cfg: cfg}, nil
}

// Descriptor is the provider's channel contract, for provider.Bind.
func (b *Binding) Descriptor() provider.Descriptor { return b.provider.Descriptor() }

// Sessions is the browser-compute surface the runner drives.
func (b *Binding) Sessions() browser.Sessions { return b.provider.Sessions() }

// Pages is the element-ref page driver, or nil when runs drive by screenshot
// coordinates.
func (b *Binding) Pages() browser.Pages { return b.provider.Pages() }

// NewReasoner builds the browser reasoner over the model registry. It is the
// runner's cognition; kept here so the composition root supplies the registry
// once and the runner stays free of driver wiring.
func (b *Binding) NewReasoner(models *modeldriver.Registry) *reasoner {
	r := newReasoner(models)
	r.recorder = b.store
	return r
}

// Vocabulary is the capability vocabulary for the managed catalog.
func Vocabulary() shadway.Vocabulary { return browser.Actions }

// ManagedActions lists the actions activated in the managed catalog.
func ManagedActions() []string {
	return []string{browser.ActionRun, browser.ActionGetRun, browser.ActionCancelRun}
}
