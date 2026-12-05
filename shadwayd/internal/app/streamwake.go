package app

import (
	"context"
	"log/slog"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/threads"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
)

// streamWaker is the process's one LISTEN connection for open streams and the
// hub that fans its notifications out to them. It exists only where the API is
// served.
type streamWaker struct {
	listener *storage.Listener
	hub      *wakehub.Hub
}

// newStreamWaker opens the listener and starts the hub. A listener that cannot
// connect at boot is not fatal: streams then poll every second as they did
// before the hub, so it logs and returns nil.
func newStreamWaker(store *storage.Store, logger *slog.Logger) *streamWaker {
	l, err := store.Listen(context.Background(), logger,
		storage.ChannelEventAppended, storage.ChannelThreadChanged, storage.ChannelThreadEvent,
		storage.ChannelCallChanged, storage.ChannelBrowserRunChanged)
	if err != nil {
		logger.Warn("streams: listener unavailable, streams will poll every second", "err", err)
		return nil
	}
	return &streamWaker{listener: l, hub: wakehub.New(l.Notifications(), wakehub.DefaultRoutes())}
}

// Hub returns the fan-out hub, or nil (never a typed nil in an interface) when
// no listener is running.
func (w *streamWaker) Hub() *wakehub.Hub {
	if w == nil {
		return nil
	}
	return w.hub
}

// ThreadRelay carries thread reply events between API processes over the
// same listener, or returns a nil interface when no listener is running.
func (w *streamWaker) ThreadRelay(store *storage.Store) threads.Relay {
	if w == nil {
		return nil
	}
	return threadRelay{store: store, hub: w.hub}
}

// threadRelay sends reply events as NOTIFYs and receives them from the hub.
type threadRelay struct {
	store *storage.Store
	hub   *wakehub.Hub
}

var _ threads.Relay = threadRelay{}

func (r threadRelay) Send(ctx context.Context, payload string) error {
	return r.store.Notify(ctx, storage.ChannelThreadEvent, payload)
}

func (r threadRelay) Subscribe(fn func(payload string)) (cancel func()) {
	return r.hub.Handle(storage.ChannelThreadEvent, fn)
}

// Close stops the hub and the listener. Safe on a nil waker.
func (w *streamWaker) Close() {
	if w == nil {
		return
	}
	w.hub.Close()
	w.listener.Close()
}
