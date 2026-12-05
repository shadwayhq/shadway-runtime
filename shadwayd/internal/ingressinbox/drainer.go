package ingressinbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// Drainer defaults. Zero Config fields select them.
const (
	defaultConcurrency = 8
	defaultBatch       = 64
	defaultLeaseTTL    = time.Minute
	defaultSweep       = 5 * time.Second
	// maxRetryBackoff caps the wait between routes of a failing delivery.
	maxRetryBackoff = 5 * time.Minute
	// busyRetry is the wait when another worker holds the pipeline's dedupe
	// lease on the same provider event: it will finish or release shortly.
	busyRetry = time.Second
	// poisonRetry is the wait before re-reading a held event that does not
	// decode. Nothing routes it until the code that wrote it is fixed.
	poisonRetry = time.Hour
)

// ErrSkipped, returned by a Router, hands the event back untouched (no attempt
// counted, schedule unchanged) for another drainer. The production pipeline
// never returns it; drainers that share an inbox but not a pipeline do.
var ErrSkipped = errors.New("ingressinbox: event skipped")

// Router is the SDK ingress pipeline. Satisfied by *ingress.Router.
type Router interface {
	Route(ctx context.Context, raw ingress.RawEvent) (ingress.Disposition, error)
}

// TenantResolver names the organization an event would wake, or "" when it
// correlates to nothing. The drainer uses it only for the per-tenant rate.
type TenantResolver interface {
	Tenant(ctx context.Context, ev ingress.RawEvent) (orgID string, err error)
}

// Config paces the drainer.
type Config struct {
	// Concurrency is how many held events one worker routes at once.
	Concurrency int
	// Batch bounds one lease pass; a full batch is followed at once by the next.
	Batch int
	// LeaseTTL is how long a worker holds an event it is routing before
	// another worker may take it over.
	LeaseTTL time.Duration
	// Sweep paces the backstop pass for a notification lost in a reconnect.
	Sweep time.Duration
	// OrgPerSecond and OrgBurst bound how fast one organization's events are
	// routed by one worker, so a tenant's webhook storm cannot starve the
	// others' events queued behind it. An event over the rate is postponed,
	// not failed. Zero OrgPerSecond disables the limit.
	OrgPerSecond float64
	OrgBurst     int
	// Now is the clock; nil uses the wall clock.
	Now func() time.Time
}

// Drainer routes held events on a worker. Start it once; Stop waits for it.
type Drainer struct {
	gate    *workgate.Gate
	store   *storage.Store
	router  Router
	tenants TenantResolver
	log     *slog.Logger
	cfg     Config
	limiter *orgLimiter

	kick     chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
}

// NewDrainer builds a drainer over the inbox in store. tenants may be nil,
// which disables the per-tenant limit.
func NewDrainer(store *storage.Store, router Router, tenants TenantResolver, logger *slog.Logger, cfg Config) *Drainer {
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = defaultConcurrency
	}
	if cfg.Batch <= 0 {
		cfg.Batch = defaultBatch
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	if cfg.Sweep <= 0 {
		cfg.Sweep = defaultSweep
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	var limiter *orgLimiter
	if cfg.OrgPerSecond > 0 && tenants != nil {
		burst := cfg.OrgBurst
		if burst <= 0 {
			burst = int(2*cfg.OrgPerSecond) + 1
		}
		limiter = newOrgLimiter(cfg.OrgPerSecond, float64(burst), cfg.Now)
	}
	return &Drainer{
		store: store, router: router, tenants: tenants, log: logger, cfg: cfg, limiter: limiter,
		kick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// Kick asks for a drain pass now. It never blocks.
func (d *Drainer) Kick() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// Start begins draining. Call once, after whatever the router wakes is ready.
func (d *Drainer) Start() { go d.run() }

// Stop ends draining and waits for in-flight routes. Events it leased and did
// not finish are taken over by another worker when their lease expires.
func (d *Drainer) Stop() {
	d.stopOnce.Do(func() { close(d.stop) })
	<-d.done
}

func (d *Drainer) run() {
	defer close(d.done)
	ticker := time.NewTicker(d.cfg.Sweep)
	defer ticker.Stop()
	for {
		d.drain()
		select {
		case <-d.stop:
			return
		case <-ticker.C:
		case <-d.kick:
		}
	}
}

// drain routes every due event, a leased batch at a time, each batch in
// parallel up to Concurrency.
func (d *Drainer) drain() {
	for {
		select {
		case <-d.stop:
			return
		default:
		}
		if !d.gate.Open() {
			return
		}
		token := "inbox-" + randToken()
		now := d.cfg.Now().UTC()
		ctx, cancel := context.WithTimeout(context.Background(), d.cfg.LeaseTTL)
		batch, err := d.store.LeaseIngressEvents(ctx, token, now.Add(d.cfg.LeaseTTL), now, d.cfg.Batch)
		if err != nil {
			cancel()
			d.log.Warn("ingressinbox: lease held events", "error", err)
			return
		}
		sem := make(chan struct{}, d.cfg.Concurrency)
		var wg sync.WaitGroup
		for _, h := range batch {
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				d.route(ctx, token, h)
			}()
		}
		wg.Wait()
		cancel()
		if len(batch) < d.cfg.Batch {
			return
		}
	}
}

// route runs one held event through the pipeline and settles its row.
func (d *Drainer) route(ctx context.Context, token string, h storage.IngressDelivery) {
	now := d.cfg.Now().UTC()
	ev, err := Decode(h.Event)
	if err != nil {
		d.log.Error("ingressinbox: held event does not decode", "provider", h.Provider, "event", h.ProviderEventID, "error", err)
		d.settle(h, d.store.RetryIngressEvent(ctx, h.ID, token, now.Add(poisonRetry), err.Error()))
		return
	}
	if d.limiter != nil {
		org, err := d.tenants.Tenant(ctx, ev)
		if err != nil {
			// The pipeline correlates again and reports its own failure; the
			// limit is a fairness aid, not a gate, so route unlimited.
			d.log.Warn("ingressinbox: resolve tenant", "provider", h.Provider, "event", h.ProviderEventID, "error", err)
		}
		if wait, ok := d.limiter.reserve(org); !ok {
			d.settle(h, d.store.PostponeIngressEvent(ctx, h.ID, token, now.Add(wait)))
			return
		}
	}
	disposition, err := d.router.Route(ctx, ev)
	if errors.Is(err, ErrSkipped) {
		d.settle(h, d.store.ReleaseHeldIngressEvent(ctx, h.ID, token))
		return
	}
	if err != nil {
		wait := retryBackoff(h.Attempts)
		level := slog.LevelWarn
		if errors.Is(err, ingress.ErrEventInProgress) {
			wait, level = busyRetry, slog.LevelInfo
		}
		d.log.Log(ctx, level, "ingressinbox: route", "provider", h.Provider, "event", h.ProviderEventID,
			"attempts", h.Attempts+1, "error", err)
		d.settle(h, d.store.RetryIngressEvent(ctx, h.ID, token, now.Add(wait), err.Error()))
		return
	}
	d.log.Info("ingress: handled", "provider", h.Provider, "event", h.ProviderEventID, "disposition", string(disposition))
	d.settle(h, d.store.CompleteIngressEvent(ctx, h.ID, token))
}

// settle logs a failed row update. The lease then expires and another pass
// routes the event again, which the pipeline's dedupe makes safe.
func (d *Drainer) settle(h storage.IngressDelivery, err error) {
	if err != nil {
		d.log.Warn("ingressinbox: settle held event", "provider", h.Provider, "event", h.ProviderEventID, "error", err)
	}
}

// retryBackoff is 1s, 2s, 4s ... capped at maxRetryBackoff.
func retryBackoff(attempts int) time.Duration {
	if attempts > 16 {
		return maxRetryBackoff
	}
	return min(time.Second<<attempts, maxRetryBackoff)
}

func randToken() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// UseGate stops the drainer claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (d *Drainer) UseGate(g *workgate.Gate) { d.gate = g }
