package sse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
)

// BrowserRunSource reads a browser run as a visit for its stream. Satisfied
// by service.BrowserRuns.
type BrowserRunSource interface {
	Visit(ctx context.Context, orgID, mode, id string, cache *service.LiveCache) (service.BrowserVisit, error)
	Version(ctx context.Context, orgID, mode, id string) (string, error)
}

// browserSettleGrace is how long a stream stays open after its run finishes,
// for the last frames, which are stored after the run settles.
const browserSettleGrace = 2 * time.Minute

// ServeBrowserRun streams one browser run as whole visit snapshots: first,
// then whenever the run, its steps or its frames change. A snapshot carries
// the live view of the run's current session, so a viewer learns that its
// session was replaced from the same event that brings the new one; nothing
// has to poll for it. The stream ends browserSettleGrace after the run ends.
func (h *Handler) ServeBrowserRun(src BrowserRunSource, render func(service.BrowserVisit) any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		p, ok := reqctx.PrincipalFrom(ctx)
		if !ok {
			apierror.Write(w, r, fmt.Errorf("sse: no authenticated principal in context"))
			return
		}
		release, ok := h.conns.acquire(p.OrgID, p.CredentialID)
		if !ok {
			writeStreamAtCapacity(w, r)
			return
		}
		defer release()
		id := r.PathValue("browser_run")

		// Subscribe before the first read, so a change that commits between
		// the two still wakes the stream.
		var wake <-chan struct{}
		if h.waker != nil {
			var cancel func()
			wake, cancel = h.waker.Subscribe(wakehub.BrowserRunKey(id))
			defer cancel()
		}
		version, err := src.Version(ctx, p.OrgID, p.Mode, id)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				apierror.Write(w, r, apierror.New(apierror.CodeResourceMissing, "No such browser run."))
				return
			}
			apierror.Write(w, r, apierror.Internal(err))
			return
		}
		var cache service.LiveCache
		visit, err := src.Visit(ctx, p.OrgID, p.Mode, id, &cache)
		if err != nil {
			apierror.Write(w, r, apierror.Internal(err))
			return
		}
		h.log.InfoContext(ctx, "browser run stream opened", "browser_run", id, "org_id", p.OrgID, "actor_id", p.ActorID)
		header := w.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		if err := writeVisit(w, rc, version, render(visit)); err != nil {
			return
		}
		h.followBrowserRun(ctx, w, rc, src, render, p.OrgID, p.Mode, id, version, visit, &cache, wake)
	}
}

func (h *Handler) followBrowserRun(
	ctx context.Context, w http.ResponseWriter, rc *http.ResponseController,
	src BrowserRunSource, render func(service.BrowserVisit) any,
	orgID, mode, id, version string, visit service.BrowserVisit, cache *service.LiveCache, wake <-chan struct{},
) {
	poll := time.NewTicker(h.poll)
	defer poll.Stop()
	heartbeat := time.NewTicker(h.heartbeat)
	defer heartbeat.Stop()
	lastActivity := time.Now()
	for !visitSettled(visit) {
		var more bool
		if lastActivity, more = h.waitForRead(ctx, w, rc, "browser run "+id, wake, poll.C, heartbeat.C, lastActivity); !more {
			return
		}
		current, err := src.Version(ctx, orgID, mode, id)
		if err != nil {
			h.log.Error("sse: read browser run version", "browser_run", id, "error", err)
			return
		}
		// A running run with no view yet (the vendor's player was still
		// starting) is re-read on every tick, not only on a change, so the
		// view arrives as soon as the vendor has it.
		if current == version && !awaitingView(visit) {
			continue
		}
		next, err := src.Visit(ctx, orgID, mode, id, cache)
		if err != nil {
			h.log.Error("sse: read browser run", "browser_run", id, "error", err)
			return
		}
		if current == version && next.Live == nil {
			continue
		}
		if err := writeVisit(w, rc, current, render(next)); err != nil {
			return
		}
		version, visit, lastActivity = current, next, time.Now()
	}
}

// awaitingView reports a run that should be watchable but has no view yet.
func awaitingView(v service.BrowserVisit) bool {
	return v.Run.Status == storage.BrowserRunRunning && v.Live == nil && (!v.Run.Sensitive || v.Run.Masked)
}

// visitSettled reports whether a run will change no more.
func visitSettled(v service.BrowserVisit) bool {
	if !storage.BrowserRunTerminal(v.Run.Status) {
		return false
	}
	return v.Run.FinishedAt == nil || time.Since(*v.Run.FinishedAt) > browserSettleGrace
}

func writeVisit(w http.ResponseWriter, rc *http.ResponseController, version string, view any) error {
	data, err := json.Marshal(view)
	if err != nil {
		return fmt.Errorf("encode browser visit: %w", err)
	}
	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := fmt.Fprintf(w, "id: %s\nevent: browser_visit\ndata: %s\n\n", version, data); err != nil {
		return err
	}
	return rc.Flush()
}
