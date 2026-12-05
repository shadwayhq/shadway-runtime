package connections

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/webhook"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

const (
	watchBatch         = 50
	maxDeliveryBytes   = 1 << 20
	pollErrorBackoff   = 5 * time.Minute
	defaultRenewBefore = 24 * time.Hour
	// renewScan looks this far ahead for subscriptions to renew; each is
	// renewed once inside its own RenewBefore window.
	renewScan = 3 * 24 * time.Hour
)

// WatchStore is the persistence triggers need.
type WatchStore interface {
	UpsertConnectorWatch(ctx context.Context, connectionID, trigger string, params map[string]string, paramsKey string) (storage.ConnectorWatch, error)
	ConnectorWatchByHook(ctx context.Context, hookID string) (storage.ConnectorWatch, error)
	DeleteConnectorWatch(ctx context.Context, connectionID, trigger, paramsKey string) (storage.ConnectorWatch, error)
	DueConnectorWatches(ctx context.Context, now time.Time, limit int32) ([]storage.ConnectorWatch, error)
	RenewableConnectorWatches(ctx context.Context, before time.Time, limit int32) ([]storage.ConnectorWatch, error)
	AdvanceConnectorWatch(ctx context.Context, id string, old, next *string, polledAt, nextPoll time.Time, lastError string) error
	SetConnectorWatchSubscription(ctx context.Context, id, vendorID, resourceID, resource string, expiresAt *time.Time) error
	NudgeConnectorWatch(ctx context.Context, id string, at time.Time) error
	InsertConnectorEvent(ctx context.Context, e storage.ConnectorEvent) (bool, error)
}

// Watches runs connector triggers: every watched trigger polls from its
// cursor on its interval (the backstop), and a pushed delivery only makes the
// next poll due now. Events are recorded once per (watch, event key), so a
// redelivered webhook, an overlapping poll or a replayed page records nothing
// twice. The automation runtime consumes the recorded events.
type Watches struct {
	svc   *Service
	store WatchStore
}

// NewWatches builds the trigger runner over the service.
func NewWatches(svc *Service, store WatchStore) *Watches {
	return &Watches{svc: svc, store: store}
}

func (w *Watches) adapter(connectorID, trigger string) (connectors.Connector, connectors.Trigger, error) {
	adapter, ok := w.svc.cfg.Registry.Get(connectorID)
	if !ok {
		return nil, connectors.Trigger{}, ErrNotFound
	}
	t, ok := adapter.Manifest().Trigger(trigger)
	if !ok {
		return nil, connectors.Trigger{}, fmt.Errorf("%w: %s has no trigger %q", ErrInput, connectorID, trigger)
	}
	if _, ok := adapter.(connectors.Poller); !ok {
		return nil, connectors.Trigger{}, fmt.Errorf("%w: %s cannot watch triggers", ErrInput, connectorID)
	}
	return adapter, t, nil
}

// Watch starts watching a trigger on a connection: it takes a baseline
// cursor, so history does not fire, and subscribes for pushes when the app
// supports them and this deployment can receive them.
func (w *Watches) Watch(ctx context.Context, orgID, mode, connectionID, trigger string, params map[string]string) (storage.ConnectorWatch, error) {
	rec, err := w.svc.cfg.Store.Connection(ctx, orgID, mode, connectionID)
	if err != nil {
		return storage.ConnectorWatch{}, ErrNotFound
	}
	adapter, spec, err := w.adapter(rec.ConnectorID, trigger)
	if err != nil {
		return storage.ConnectorWatch{}, err
	}
	conn, err := w.svc.Open(ctx, orgID, mode, connectionID)
	if err != nil {
		return storage.ConnectorWatch{}, err
	}
	watch, err := w.store.UpsertConnectorWatch(ctx, connectionID, trigger, params, paramsKey(params))
	if err != nil {
		return storage.ConnectorWatch{}, err
	}
	watch.Params = params
	watch.OrgID, watch.Mode, watch.ConnectorID = orgID, mode, rec.ConnectorID
	if watch.Cursor == nil {
		baseline, err := adapter.(connectors.Poller).Poll(ctx, conn, watchOf(watch), "")
		if err != nil {
			return storage.ConnectorWatch{}, err
		}
		now := w.svc.now()
		if err := w.store.AdvanceConnectorWatch(ctx, watch.ID, nil, &baseline.Cursor, now, now.Add(interval(spec)), ""); err != nil && !errors.Is(err, storage.ErrCursorMoved) {
			return storage.ConnectorWatch{}, err
		}
		watch.Cursor = &baseline.Cursor
	}
	if sub, ok := adapter.(connectors.Subscriber); ok && spec.Kind == connectors.TriggerWebhook && watch.VendorSubscriptionID == "" {
		if err := w.subscribe(ctx, sub, conn, watch, spec); err != nil {
			// Push is an optimization; the poll still runs. Record why.
			w.svc.log.Warn("connections: subscribe trigger", "connection", connectionID, "trigger", trigger, "error", err)
		}
	}
	return watch, nil
}

func (w *Watches) subscribe(ctx context.Context, sub connectors.Subscriber, conn connectors.Connection, watch storage.ConnectorWatch, spec connectors.Trigger) error {
	if w.svc.cfg.HookBaseURL == "" {
		return errors.New("no public webhook address is configured")
	}
	until := w.svc.now().Add(time.Duration(spec.Webhook.MaxLifetimeMinutes) * time.Minute)
	target := connectors.WebhookTarget{
		ID: watch.ID, URL: w.hookURL(watch.HookID), Secret: w.secret(watch.ID), Until: until,
	}
	got, err := sub.Subscribe(ctx, conn, watchOf(watch), target)
	if err != nil {
		return err
	}
	return w.store.SetConnectorWatchSubscription(ctx, watch.ID, got.VendorID, got.ResourceID, got.Resource, &got.ExpiresAt)
}

// Unwatch stops a trigger and removes its vendor subscription.
func (w *Watches) Unwatch(ctx context.Context, orgID, mode, connectionID, trigger string, params map[string]string) error {
	rec, err := w.svc.cfg.Store.Connection(ctx, orgID, mode, connectionID)
	if err != nil {
		return ErrNotFound
	}
	watch, err := w.store.DeleteConnectorWatch(ctx, connectionID, trigger, paramsKey(params))
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if watch.VendorSubscriptionID == "" {
		return nil
	}
	adapter, ok := w.svc.cfg.Registry.Get(rec.ConnectorID)
	sub, subOK := adapter.(connectors.Subscriber)
	if !ok || !subOK {
		return nil
	}
	conn, err := w.svc.Open(ctx, orgID, mode, connectionID)
	if err != nil {
		return nil
	}
	if err := sub.Unsubscribe(ctx, conn, subscriptionOf(watch)); err != nil {
		w.svc.log.Warn("connections: unsubscribe trigger", "connection", connectionID, "trigger", trigger, "error", err)
	}
	return nil
}

// PollDue polls every due watch once and returns how many it polled.
func (w *Watches) PollDue(ctx context.Context) (int, error) {
	due, err := w.store.DueConnectorWatches(ctx, w.svc.now(), watchBatch)
	if err != nil {
		return 0, err
	}
	for _, watch := range due {
		if ctx.Err() != nil {
			break
		}
		w.poll(ctx, watch)
	}
	return len(due), nil
}

func (w *Watches) poll(ctx context.Context, watch storage.ConnectorWatch) {
	now := w.svc.now()
	adapter, spec, err := w.adapter(watch.ConnectorID, watch.TriggerKey)
	if err != nil {
		w.record(ctx, watch, watch.Cursor, now.Add(pollErrorBackoff), "The trigger is no longer offered.")
		return
	}
	conn, err := w.svc.Open(ctx, watch.OrgID, watch.Mode, watch.ConnectionID)
	if err != nil {
		w.record(ctx, watch, watch.Cursor, now.Add(pollErrorBackoff), connectors.MessageOf(err))
		return
	}
	cursor := ""
	if watch.Cursor != nil {
		cursor = *watch.Cursor
	}
	result, err := adapter.(connectors.Poller).Poll(ctx, conn, watchOf(watch), cursor)
	if err != nil {
		w.record(ctx, watch, watch.Cursor, now.Add(pollErrorBackoff), connectors.MessageOf(err))
		return
	}
	for _, ev := range result.Events {
		payload, err := json.Marshal(ev.Data)
		if err != nil {
			payload = []byte(`{}`)
		}
		if _, err := w.store.InsertConnectorEvent(ctx, storage.ConnectorEvent{
			WatchID: watch.ID, ConnectionID: watch.ConnectionID, OrgID: watch.OrgID, Mode: watch.Mode,
			TriggerKey: watch.TriggerKey, EventKey: ev.Key, ItemID: ev.ItemID, Payload: payload,
		}); err != nil {
			// The cursor is not advanced, so the next poll re-reads these
			// changes and the dedupe key absorbs the ones already recorded.
			w.svc.log.Warn("connections: record trigger event", "watch", watch.ID, "error", err)
			return
		}
	}
	next := now.Add(interval(spec))
	if result.More {
		next = now
	}
	w.record(ctx, watch, &result.Cursor, next, "")
}

func (w *Watches) record(ctx context.Context, watch storage.ConnectorWatch, cursor *string, next time.Time, lastError string) {
	err := w.store.AdvanceConnectorWatch(ctx, watch.ID, watch.Cursor, cursor, w.svc.now(), next, lastError)
	if err != nil && !errors.Is(err, storage.ErrCursorMoved) {
		w.svc.log.Warn("connections: advance trigger", "watch", watch.ID, "error", err)
	}
}

// RenewDue renews vendor subscriptions nearing expiry. A subscription the
// vendor no longer knows is created again.
func (w *Watches) RenewDue(ctx context.Context) (int, error) {
	now := w.svc.now()
	due, err := w.store.RenewableConnectorWatches(ctx, now.Add(renewScan), watchBatch)
	if err != nil {
		return 0, err
	}
	renewed := 0
	for _, watch := range due {
		adapter, spec, err := w.adapter(watch.ConnectorID, watch.TriggerKey)
		if err != nil || spec.Webhook == nil {
			continue
		}
		before := time.Duration(spec.Webhook.RenewBeforeMinutes) * time.Minute
		if before <= 0 {
			before = defaultRenewBefore
		}
		if watch.SubscriptionExpiresAt != nil && watch.SubscriptionExpiresAt.Sub(now) > before {
			continue
		}
		sub, ok := adapter.(connectors.Subscriber)
		if !ok {
			continue
		}
		conn, err := w.svc.Open(ctx, watch.OrgID, watch.Mode, watch.ConnectionID)
		if err != nil {
			continue
		}
		until := now.Add(time.Duration(spec.Webhook.MaxLifetimeMinutes) * time.Minute)
		got, err := sub.Renew(ctx, conn, subscriptionOf(watch), until)
		if connectors.CodeOf(err) == connectors.CodeNotFound {
			err = w.subscribe(ctx, sub, conn, watch, spec)
			if err == nil {
				renewed++
			}
			continue
		}
		if err != nil {
			w.svc.log.Warn("connections: renew subscription", "watch", watch.ID, "error", err)
			continue
		}
		if err := w.store.SetConnectorWatchSubscription(ctx, watch.ID, got.VendorID, got.ResourceID, got.Resource, &got.ExpiresAt); err != nil {
			w.svc.log.Warn("connections: record renewal", "watch", watch.ID, "error", err)
			continue
		}
		renewed++
	}
	return renewed, nil
}

// Deliver handles one inbound webhook delivery for a hook: it authenticates
// the delivery through the connector, answers any handshake, and makes the
// watch's poll due now.
func (w *Watches) Deliver(ctx context.Context, hookID string, d connectors.Delivery) (connectors.Acceptance, error) {
	watch, err := w.store.ConnectorWatchByHook(ctx, hookID)
	if err != nil {
		return connectors.Acceptance{}, ErrNotFound
	}
	adapter, ok := w.svc.cfg.Registry.Get(watch.ConnectorID)
	sub, subOK := adapter.(connectors.Subscriber)
	if !ok || !subOK {
		return connectors.Acceptance{}, ErrNotFound
	}
	acc, err := sub.Accept(subscriptionOf(watch), w.secret(watch.ID), d)
	if err != nil {
		return connectors.Acceptance{}, err
	}
	if acc.Nudge {
		if err := w.store.NudgeConnectorWatch(ctx, watch.ID, w.svc.now()); err != nil {
			return connectors.Acceptance{}, err
		}
	}
	return acc, nil
}

// Handler serves POST /ingress/connectors/{hook}. Deliveries authenticate by
// the unguessable hook and the connector's own verification; there is no API
// key on this path.
func (w *Watches) Handler() http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hook := r.PathValue("hook")
		body, err := io.ReadAll(io.LimitReader(r.Body, maxDeliveryBytes+1))
		if err != nil || len(body) > maxDeliveryBytes {
			http.Error(rw, "delivery too large", http.StatusRequestEntityTooLarge)
			return
		}
		acc, err := w.Deliver(r.Context(), hook, connectors.Delivery{Header: r.Header, Query: r.URL.Query(), Body: body})
		switch {
		case errors.Is(err, ErrNotFound):
			http.NotFound(rw, r)
			return
		case errors.Is(err, webhook.ErrUnverified):
			http.Error(rw, "unverified", http.StatusUnauthorized)
			return
		case err != nil:
			http.Error(rw, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if acc.ContentType != "" {
			rw.Header().Set("Content-Type", acc.ContentType)
		}
		status := acc.Status
		if status == 0 {
			status = http.StatusAccepted
		}
		rw.WriteHeader(status)
		_, _ = rw.Write(acc.Body)
	})
}

// Loop runs PollDue and RenewDue on a ticker until Stop.
type Loop struct {
	gate    *workgate.Gate
	watches *Watches
	every   time.Duration
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
	started bool
}

// NewLoop returns a loop that ticks every interval.
func NewLoop(watches *Watches, every time.Duration) *Loop {
	return &Loop{watches: watches, every: every, stop: make(chan struct{}), done: make(chan struct{})}
}

// Start runs the loop in a goroutine that Stop ends and waits for.
func (l *Loop) Start() {
	l.started = true
	go func() {
		defer close(l.done)
		ticker := time.NewTicker(l.every)
		defer ticker.Stop()
		for {
			if l.gate.Open() {
				ctx, cancel := context.WithTimeout(context.Background(), l.every*4)
				if _, err := l.watches.RenewDue(ctx); err != nil {
					l.watches.svc.log.Warn("connections: renew subscriptions", "error", err)
				}
				if _, err := l.watches.PollDue(ctx); err != nil {
					l.watches.svc.log.Warn("connections: poll triggers", "error", err)
				}
				cancel()
			}
			select {
			case <-l.stop:
				return
			case <-ticker.C:
			}
		}
	}()
}

// Stop signals the loop and waits for it to exit.
func (l *Loop) Stop() {
	l.once.Do(func() { close(l.stop) })
	if l.started {
		<-l.done
	}
}

func (w *Watches) hookURL(hookID string) string {
	return strings.TrimRight(w.svc.cfg.HookBaseURL, "/") + "/ingress/connectors/" + hookID
}

func (w *Watches) secret(watchID string) string {
	return webhook.DeriveSecret(w.svc.cfg.MasterKey, "connector-watch", watchID)
}

func watchOf(w storage.ConnectorWatch) connectors.Watch {
	return connectors.Watch{Trigger: w.TriggerKey, Params: w.Params}
}

// paramsKey is the canonical digest of a watch's params.
func paramsKey(params map[string]string) string {
	if len(params) == 0 {
		return ""
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = h.Write([]byte(k + "\x00" + params[k] + "\x00"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func subscriptionOf(w storage.ConnectorWatch) connectors.Subscription {
	sub := connectors.Subscription{
		ID: w.ID, Trigger: w.TriggerKey, VendorID: w.VendorSubscriptionID, ResourceID: w.VendorResourceID, Resource: w.VendorResource,
	}
	if w.SubscriptionExpiresAt != nil {
		sub.ExpiresAt = *w.SubscriptionExpiresAt
	}
	return sub
}

func interval(t connectors.Trigger) time.Duration {
	if t.Poll.IntervalSeconds <= 0 {
		return 5 * time.Minute
	}
	return time.Duration(t.Poll.IntervalSeconds) * time.Second
}

// CallbackHandler serves GET /v1/connections/oauth/callback. It redirects to
// the dashboard's /connected page, or to the next sign-in step. Without a
// dashboard address it shows a short page instead.
func CallbackHandler(svc *Service) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		result := svc.Callback(r.Context(), r.URL.Query())
		rw.Header().Set("Cache-Control", "no-store")
		rw.Header().Set("Referrer-Policy", "no-referrer")
		if result.Next != "" {
			http.Redirect(rw, r, result.Next, http.StatusFound)
			return
		}
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		status, message := http.StatusOK, "You're connected. You can close this window."
		if result.Status != "connected" {
			status, message = http.StatusBadRequest, "The connection could not be completed. Close this window and try again."
		}
		rw.WriteHeader(status)
		_, _ = io.WriteString(rw, "<!doctype html><meta charset=utf-8><title>Shadway</title><p>"+message+"</p>")
	})
}

// UseGate stops the loop claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (l *Loop) UseGate(g *workgate.Gate) { l.gate = g }
