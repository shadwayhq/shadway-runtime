package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// configurationWaker tells a running job that the person changed its
// instructions, through the same task signal a finished browser run uses, so
// a job parked on a long run hears it at once. The signal carries only the
// version: the instructions themselves reach the planner from the job's
// configuration, which it reloads every wake, never from the signal.
type configurationWaker struct {
	router *signals.TaskSignalRouter
	clock  shadway.Clock
	logger *slog.Logger
}

// configurationWaker returns nil where no waker is wired; the job then sees
// a change on its next wake.
func (a *App) configurationWaker(store *storage.Store, clock shadway.Clock, logger *slog.Logger) service.ConfigurationWaker {
	waker := a.ingressWaker()
	if waker == nil {
		return nil
	}
	router, err := signals.New(store, waker)
	if err != nil {
		logger.Warn("app: configuration waker unavailable", "error", err)
		return nil
	}
	return configurationWaker{router: router, clock: clock, logger: logger}
}

func (w configurationWaker) ConfigurationChanged(ctx context.Context, mandateID string, version int32) {
	err := w.router.Route(ctx, signals.Signal{
		Source: "mandate", SignalID: fmt.Sprintf("%s:config:%d", mandateID, version),
		Capability: "mandate", Kind: agent.SignalConfigurationChanged, TaskID: mandateID,
		Payload:    map[string]any{"config_version": version},
		OccurredAt: w.clock.Now().UTC(),
	})
	switch {
	case errors.Is(err, storage.ErrNotFound):
		// A job that has not started has no run to wake; it starts on the new
		// configuration.
	case err != nil:
		w.logger.Warn("app: wake a job on its configuration change", "mandate", mandateID, "version", version, "error", err)
	}
}
