// Package wakehub fans one process's Postgres notifications out to the many
// long-lived streams it serves, so a thousand open event streams cost one
// LISTEN connection and zero idle queries instead of a thousand one-second
// polls.
//
// A wake is only a hint that something a stream follows may have changed. The
// stream still reads its table to find out what, which is why a wake carries no
// data, why wakes for one subscriber coalesce into a single pending signal, and
// why a lost wake is harmless: every stream keeps a slow backstop poll. The hub
// never decides what a stream delivers, only when it looks.
package wakehub

import (
	"strings"
	"sync"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Router maps one notification payload on a channel to the subscription keys it
// wakes. A payload it cannot parse maps to no keys.
type Router func(payload string) []string

// Hub routes notifications to subscribers by key. The zero value is not usable;
// build one with New and Close it at shutdown.
type Hub struct {
	routes map[string]Router

	mu       sync.Mutex
	subs     map[string]map[*subscriber]struct{}
	handlers map[string]map[*handler]struct{}

	stop chan struct{}
	done chan struct{}
}

type subscriber struct {
	key string
	ch  chan struct{}
}

type handler struct {
	fn func(payload string)
}

// New starts routing notes by channel through routes until Close or until notes
// is closed. A notification on storage.ListenerResubscribed wakes every
// subscriber, since whatever was sent while the listener was down is gone.
func New(notes <-chan storage.Notification, routes map[string]Router) *Hub {
	h := &Hub{
		routes:   routes,
		subs:     make(map[string]map[*subscriber]struct{}),
		handlers: make(map[string]map[*handler]struct{}),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go h.run(notes)
	return h
}

// Subscribe registers interest in key. wake receives a value whenever a
// notification routes to key; wakes that arrive before the previous one is
// consumed collapse into it. cancel unregisters and must be called once.
//
// Subscribe before the first read of whatever the key guards, so a change that
// commits between the read and the subscription still wakes the caller.
func (h *Hub) Subscribe(key string) (wake <-chan struct{}, cancel func()) {
	s := &subscriber{key: key, ch: make(chan struct{}, 1)}
	h.mu.Lock()
	set, ok := h.subs[key]
	if !ok {
		set = make(map[*subscriber]struct{})
		h.subs[key] = set
	}
	set[s] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	return s.ch, func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if set, ok := h.subs[key]; ok {
				delete(set, s)
				if len(set) == 0 {
					delete(h.subs, key)
				}
			}
		})
	}
}

// Handle delivers every payload on channel to fn, for the rare consumer that
// needs the notification's content rather than a wake (the thread reply
// relay). fn runs on the routing goroutine and must not block. cancel
// unregisters it and must be called once.
func (h *Hub) Handle(channel string, fn func(payload string)) (cancel func()) {
	hd := &handler{fn: fn}
	h.mu.Lock()
	set, ok := h.handlers[channel]
	if !ok {
		set = make(map[*handler]struct{})
		h.handlers[channel] = set
	}
	set[hd] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.handlers[channel], hd)
		})
	}
}

// Subscribers reports how many subscriptions are open, for metrics and tests.
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, set := range h.subs {
		n += len(set)
	}
	return n
}

// Close stops routing and waits for the loop to exit. Subscribers keep their
// channels and fall back to their backstop polls. Safe to call once.
func (h *Hub) Close() {
	close(h.stop)
	<-h.done
}

func (h *Hub) run(notes <-chan storage.Notification) {
	defer close(h.done)
	for {
		select {
		case <-h.stop:
			return
		case n, ok := <-notes:
			if !ok {
				return
			}
			h.route(n)
		}
	}
}

func (h *Hub) route(n storage.Notification) {
	if n.Channel == storage.ListenerResubscribed {
		h.wakeAll()
		return
	}
	h.deliver(n)
	r, ok := h.routes[n.Channel]
	if !ok {
		return
	}
	for _, key := range r(n.Payload) {
		h.wake(key)
	}
}

// deliver hands n's payload to the channel's handlers. The handlers are
// copied out so one may cancel itself without deadlocking the hub.
func (h *Hub) deliver(n storage.Notification) {
	h.mu.Lock()
	fns := make([]func(string), 0, len(h.handlers[n.Channel]))
	for hd := range h.handlers[n.Channel] {
		fns = append(fns, hd.fn)
	}
	h.mu.Unlock()
	for _, fn := range fns {
		fn(n.Payload)
	}
}

func (h *Hub) wake(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs[key] {
		signal(s.ch)
	}
}

func (h *Hub) wakeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, set := range h.subs {
		for s := range set {
			signal(s.ch)
		}
	}
}

// signal leaves one pending wake on ch without ever blocking the router.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Subscription keys. Keys are namespaced by what they follow so one hub can
// serve every stream kind in the process.

// WorkspaceEventsKey follows every event in one workspace.
func WorkspaceEventsKey(orgID, mode string) string {
	return "events:" + orgID + "|" + mode
}

// MandateEventsKey follows one mandate's events.
func MandateEventsKey(orgID, mode, mandateID string) string {
	return "events:" + orgID + "|" + mode + "|" + mandateID
}

// ThreadKey follows one thread's saved changes.
func ThreadKey(threadID string) string {
	return "thread:" + threadID
}

// CallKey follows one call's record, transcript and notes.
func CallKey(callID string) string {
	return "call:" + callID
}

// RouteEventAppended routes storage.ChannelEventAppended's
// "org_id|mode|mandate_id" payload to the mandate's and the workspace's keys.
func RouteEventAppended(payload string) []string {
	parts := strings.Split(payload, "|")
	if len(parts) != 3 {
		return nil
	}
	return []string{
		MandateEventsKey(parts[0], parts[1], parts[2]),
		WorkspaceEventsKey(parts[0], parts[1]),
	}
}

// RouteThreadChanged routes storage.ChannelThreadChanged's thread id payload.
func RouteThreadChanged(payload string) []string {
	if payload == "" {
		return nil
	}
	return []string{ThreadKey(payload)}
}

// RouteCallChanged routes storage.ChannelCallChanged's "org_id|mode|call_id"
// payload to the call's key.
func RouteCallChanged(payload string) []string {
	parts := strings.Split(payload, "|")
	if len(parts) != 3 || parts[2] == "" {
		return nil
	}
	return []string{CallKey(parts[2])}
}

// BrowserRunKey follows one browser run's record, steps and frames.
func BrowserRunKey(runID string) string {
	return "browser_run:" + runID
}

// RouteBrowserRunChanged routes storage.ChannelBrowserRunChanged's
// "org_id|mode|run_id" payload to the run's key.
func RouteBrowserRunChanged(payload string) []string {
	parts := strings.Split(payload, "|")
	if len(parts) != 3 || parts[2] == "" {
		return nil
	}
	return []string{BrowserRunKey(parts[2])}
}

// DefaultRoutes are the routes every stream-serving process installs.
func DefaultRoutes() map[string]Router {
	return map[string]Router{
		storage.ChannelEventAppended:     RouteEventAppended,
		storage.ChannelThreadChanged:     RouteThreadChanged,
		storage.ChannelCallChanged:       RouteCallChanged,
		storage.ChannelBrowserRunChanged: RouteBrowserRunChanged,
	}
}
