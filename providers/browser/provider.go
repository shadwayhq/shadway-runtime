package browser

import (
	"errors"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/browserd"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/steel"
)

// providerName is the Descriptor identity — the vendor-neutral capability
// name, never the vendor.
const providerName = "browser"

// Default runtime bounds, applied when Config leaves them zero. Deliberately
// conservative: a run that needs more is a deployment decision, not a model
// request.
const (
	defaultMaxSteps = 40
	// A run may browse for 30 minutes in all. The vendor caps one session
	// lower on most plans (defaultSessionMinutes), so a run that long moves
	// to a fresh session partway through; see browserbind's rollover.
	defaultMaxMinutes     = 30
	defaultSessionMinutes = 15
	defaultViewportWidth  = 1280
	defaultViewportHeight = 800
)

// Config assembles one Provider at the composition root. The API key is the
// deployment's project-level material — construction-time only, never
// per-task, never in a Result or an event.
type Config struct {
	// APIKey is the deployment's Steel key.
	APIKey string
	// BaseURL overrides the vendor endpoint (tests; staged migrations). Empty
	// selects the production endpoint.
	BaseURL string
	// MaxSteps caps computer actions per run; zero selects the default (40).
	MaxSteps int
	// MaxMinutes caps a run's wall clock; zero selects the default (30).
	MaxMinutes int
	// SessionMinutes is the vendor plan's limit on one session (Steel: 15 on
	// Launch, 60 on Scale); zero selects 15. Every session the provider
	// starts is capped to it, so no caller can ask the vendor for a session
	// it would refuse.
	SessionMinutes int
	// AllowedDomains restricts where runs may browse. Snapshotted onto every
	// run. Enforcement strength is a deployment property: with the runtime's
	// egress proxy wired it is enforced below the browser; without it, it is
	// an advisory bound plus the runtime's after-the-fact host check. Empty
	// permits any http(s) destination.
	AllowedDomains []string
	// Store is the app-backed run persistence (see [RunStore]).
	Store RunStore
	// Clock is the deployment clock (never wall-clock reads).
	Clock shadway.Clock
	// Driver configures the element-ref page driver (browserd). Zero leaves
	// [Provider.Pages] nil, and runs drive by screenshot coordinates.
	Driver DriverConfig
}

// DriverConfig reaches the browserd sidecar on the local instance.
type DriverConfig struct {
	// URL is browserd's loopback address, e.g. http://127.0.0.1:8095.
	URL string
	// Token is the shared secret browserd requires.
	Token string
}

// Provider is the browser capability, assembled: the execute half, the
// reconciler, and the browser-compute surface the runtime drives. Construct
// with [New]; consume with provider.Bind(registry, p.Descriptor()) and
// [Provider.Sessions].
type Provider struct {
	client   *steel.Client
	store    RunStore
	clock    shadway.Clock
	bounds   bounds
	sessions Sessions
	pages    Pages
}

// bounds is the runtime-owned per-run snapshot source.
type bounds struct {
	maxSteps       int
	maxMinutes     int
	allowedDomains []string
	viewportWidth  int
	viewportHeight int
}

// New validates cfg and assembles the provider.
func New(cfg Config) (*Provider, error) {
	if cfg.Store == nil {
		return nil, errors.New("browser: Config.Store is required")
	}
	if cfg.Clock == nil {
		return nil, errors.New("browser: Config.Clock is required")
	}
	client, err := steel.NewClient(steel.Config{APIKey: cfg.APIKey, BaseURL: cfg.BaseURL})
	if err != nil {
		return nil, err
	}
	b := bounds{
		maxSteps:       cfg.MaxSteps,
		maxMinutes:     cfg.MaxMinutes,
		allowedDomains: cfg.AllowedDomains,
		viewportWidth:  defaultViewportWidth,
		viewportHeight: defaultViewportHeight,
	}
	if b.maxSteps <= 0 {
		b.maxSteps = defaultMaxSteps
	}
	if b.maxMinutes <= 0 {
		b.maxMinutes = defaultMaxMinutes
	}
	p := &Provider{
		client:   client,
		store:    cfg.Store,
		clock:    cfg.Clock,
		bounds:   b,
		sessions: &sessions{client: client, maxMinutes: sessionMinutes(cfg.SessionMinutes)},
	}
	if cfg.Driver.URL != "" {
		driver, err := browserd.NewClient(browserd.Config{BaseURL: cfg.Driver.URL, Token: cfg.Driver.Token})
		if err != nil {
			return nil, err
		}
		p.pages = &pages{steel: client, driver: driver}
	}
	return p, nil
}

// Descriptor returns the provider's full contract for provider.Bind. The
// channel's only mutation is the store-backed claim, so a clean result needs
// no read-back; the reconciler answers ambiguity from the same store.
func (p *Provider) Descriptor() provider.Descriptor {
	return provider.Descriptor{
		Name:       providerName,
		Capability: "browser",
		Actions:    Actions,
		Channel:    &channel{store: p.store, clock: p.clock, bounds: p.bounds},
		Reconciler: &reconciler{store: p.store},
	}
}

// Sessions returns the vendor-neutral browser-compute surface the runtime's
// run loop drives.
func (p *Provider) Sessions() Sessions { return p.sessions }

// Pages returns the element-ref page driver, or nil when no driver is
// configured.
func (p *Provider) Pages() Pages { return p.pages }

func sessionMinutes(n int) int {
	if n <= 0 {
		return defaultSessionMinutes
	}
	return n
}
