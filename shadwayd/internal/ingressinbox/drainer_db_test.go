package ingressinbox

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func testStore(t *testing.T) *storage.Store {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	s, err := storage.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeRouter routes only this test's events (their ids carry its prefix) and
// skips the rest of the shared inbox. failFirst fails that many routes first.
type fakeRouter struct {
	prefix string

	mu        sync.Mutex
	routed    []string
	failFirst int
}

func (r *fakeRouter) Route(_ context.Context, ev ingress.RawEvent) (ingress.Disposition, error) {
	if !strings.HasPrefix(ev.ProviderEventID, r.prefix) {
		return "", ErrSkipped
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failFirst > 0 {
		r.failFirst--
		return "", errors.New("record: db down")
	}
	r.routed = append(r.routed, ev.ProviderEventID)
	return ingress.DispositionRouted, nil
}

func (r *fakeRouter) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.routed)
}

// orgByKey maps an event's first correlation key to its tenant.
type orgByKey map[string]string

func (o orgByKey) Tenant(_ context.Context, ev ingress.RawEvent) (string, error) {
	if len(ev.CorrelationKeys) == 0 {
		return "", nil
	}
	return o[ev.CorrelationKeys[0]], nil
}

func heldEventFor(prefix, id, key string) ingress.RawEvent {
	return ingress.RawEvent{
		Provider: "email", ProviderEventID: prefix + id, Capability: "email", Kind: "email.delivered",
		CorrelationKeys: []string{key}, Payload: map[string]any{"message_id": id},
		ReceivedAt: time.Now().UTC(),
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newTestDrainer drains the shared inbox with a clock an hour ahead, so every
// row this test inserted is due regardless of the database's own clock.
func newTestDrainer(t *testing.T, s *storage.Store, r Router, tenants TenantResolver, cfg Config) (*Drainer, *clock) {
	t.Helper()
	c := &clock{t: time.Now().UTC().Add(time.Hour)}
	cfg.Now = c.now
	return NewDrainer(s, r, tenants, quiet(), cfg), c
}

// TestDrainerRoutesEachHeldDeliveryOnce proves a delivery the vendor sent twice
// while it waited is routed once, and a routed delivery leaves the inbox.
func TestDrainerRoutesEachHeldDeliveryOnce(t *testing.T) {
	s := testStore(t)
	prefix := ids.New("evt") + ":"
	inbox := NewInbox(s)
	ctx := context.Background()
	ev := heldEventFor(prefix, "1", "message:m1")
	for i := 0; i < 2; i++ {
		if err := inbox.Accept(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	r := &fakeRouter{prefix: prefix}
	d, _ := newTestDrainer(t, s, r, nil, Config{})
	d.drain()
	d.drain()
	if r.count() != 1 {
		t.Fatalf("routed %d times, want 1", r.count())
	}
}

// TestDrainerRetriesAFailedRoute proves a route that fails after the vendor
// was answered is retried here, after a backoff, rather than lost.
func TestDrainerRetriesAFailedRoute(t *testing.T) {
	s := testStore(t)
	prefix := ids.New("evt") + ":"
	if err := NewInbox(s).Accept(context.Background(), heldEventFor(prefix, "1", "message:m1")); err != nil {
		t.Fatal(err)
	}
	r := &fakeRouter{prefix: prefix, failFirst: 1}
	d, c := newTestDrainer(t, s, r, nil, Config{})
	d.drain()
	d.drain()
	if r.count() != 0 {
		t.Fatal("a failed route was retried inside its backoff")
	}
	c.advance(2 * time.Second)
	d.drain()
	if r.count() != 1 {
		t.Fatalf("routed %d times after the backoff, want 1", r.count())
	}
}

// TestDrainerTakesOverAnExpiredLease proves a delivery a dead worker leased is
// routed by another once the lease expires, and not before.
func TestDrainerTakesOverAnExpiredLease(t *testing.T) {
	s := testStore(t)
	prefix := ids.New("evt") + ":"
	if err := NewInbox(s).Accept(context.Background(), heldEventFor(prefix, "1", "message:m1")); err != nil {
		t.Fatal(err)
	}
	r := &fakeRouter{prefix: prefix}
	d, c := newTestDrainer(t, s, r, nil, Config{LeaseTTL: time.Minute})
	// A worker leased this delivery, then died without settling. (Leased by
	// hand: a real lease pass would take other tests' rows too.)
	if _, err := dbtest.Pool(t).Exec(context.Background(),
		`update ingress_inbox set lease_token = 'dead-worker', lease_expires_at = $2 where provider_event_id = $1`,
		prefix+"1", c.now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	d.drain()
	if r.count() != 0 {
		t.Fatal("routed a delivery another worker still holds")
	}
	c.advance(2 * time.Minute)
	d.drain()
	if r.count() != 1 {
		t.Fatalf("routed %d times after the lease expired, want 1", r.count())
	}
}

// TestDrainerSpreadsATenantsBurst proves one tenant's burst is paced while
// another tenant's delivery behind it is routed at once.
func TestDrainerSpreadsATenantsBurst(t *testing.T) {
	s := testStore(t)
	prefix := ids.New("evt") + ":"
	inbox := NewInbox(s)
	ctx := context.Background()
	for i, key := range []string{"message:a1", "message:a2", "message:a3", "message:b1"} {
		if err := inbox.Accept(ctx, heldEventFor(prefix, string(rune('0'+i)), key)); err != nil {
			t.Fatal(err)
		}
	}
	tenants := orgByKey{"message:a1": "org_a", "message:a2": "org_a", "message:a3": "org_a", "message:b1": "org_b"}
	r := &fakeRouter{prefix: prefix}
	d, c := newTestDrainer(t, s, r, tenants, Config{OrgPerSecond: 1, OrgBurst: 1})
	d.drain()
	if r.count() != 2 {
		t.Fatalf("first pass routed %d, want org_a's first and org_b's", r.count())
	}
	for want := 3; want <= 4; want++ {
		c.advance(1100 * time.Millisecond)
		d.drain()
		if r.count() != want {
			t.Fatalf("after %d paced seconds routed %d, want %d", want-2, r.count(), want)
		}
	}
}
