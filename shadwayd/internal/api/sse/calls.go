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

// CallSource reads a call for its stream. Satisfied by service.Calls.
type CallSource interface {
	Get(ctx context.Context, orgID, mode, id string) (service.CallDetail, error)
	Version(ctx context.Context, orgID, mode, id string) (string, error)
}

// callSettleGrace is how long a stream stays open after its call ends, for the
// analysis and recording that land shortly after.
const callSettleGrace = 3 * time.Minute

// callStreamMaxTail bounds how long a stream follows an ended call at all.
const callStreamMaxTail = 15 * time.Minute

// ServeCall streams one call as whole snapshots: the call first, then again
// whenever its record, transcript or notes change. A call is small and its
// changes are whole-document replacements, so a snapshot per change is both
// simpler and safer than a diff a client could misapply. The stream ends once
// the call has ended and its recording settled, or callSettleGrace after the
// end.
func (h *Handler) ServeCall(src CallSource, render func(service.CallDetail) any) http.HandlerFunc {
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
		id := r.PathValue("call_id")

		// Subscribe before the first read, so a change that commits between
		// the two still wakes the stream.
		var wake <-chan struct{}
		if h.waker != nil {
			var cancel func()
			wake, cancel = h.waker.Subscribe(wakehub.CallKey(id))
			defer cancel()
		}
		version, err := src.Version(ctx, p.OrgID, p.Mode, id)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				apierror.Write(w, r, apierror.New(apierror.CodeResourceMissing, "No such call."))
				return
			}
			apierror.Write(w, r, apierror.Internal(err))
			return
		}
		detail, err := src.Get(ctx, p.OrgID, p.Mode, id)
		if err != nil {
			apierror.Write(w, r, apierror.Internal(err))
			return
		}
		header := w.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		if err := writeCall(w, rc, version, render(detail)); err != nil {
			return
		}
		h.followCall(ctx, w, rc, src, render, p.OrgID, p.Mode, id, version, detail.Call, wake)
	}
}

func (h *Handler) followCall(
	ctx context.Context, w http.ResponseWriter, rc *http.ResponseController,
	src CallSource, render func(service.CallDetail) any,
	orgID, mode, id, version string, call storage.Call, wake <-chan struct{},
) {
	poll := time.NewTicker(h.poll)
	defer poll.Stop()
	heartbeat := time.NewTicker(h.heartbeat)
	defer heartbeat.Stop()
	lastActivity := time.Now()
	for !callSettled(call) {
		var more bool
		if lastActivity, more = h.waitForRead(ctx, w, rc, "call "+id, wake, poll.C, heartbeat.C, lastActivity); !more {
			return
		}
		current, err := src.Version(ctx, orgID, mode, id)
		if err != nil {
			h.log.Error("sse: read call version", "call", id, "error", err)
			return
		}
		if current == version {
			continue
		}
		detail, err := src.Get(ctx, orgID, mode, id)
		if err != nil {
			h.log.Error("sse: read call", "call", id, "error", err)
			return
		}
		if err := writeCall(w, rc, current, render(detail)); err != nil {
			return
		}
		version, call, lastActivity = current, detail.Call, time.Now()
	}
}

// callSettled reports whether a call will change no more: it ended and its
// recording is no longer being worked on, or it ended long enough ago that
// whatever is left arrives on the next read of the call instead.
func callSettled(c storage.Call) bool {
	if c.EndedAt == nil && c.Live() {
		return false
	}
	if c.EndedAt != nil && time.Since(*c.EndedAt) > callStreamMaxTail {
		// A recording still pending this long is retrying in the background;
		// the page reads it on its next load rather than holding a stream.
		return true
	}
	if c.RecordingStatus == storage.RecordingPending {
		return false
	}
	if c.EndedAt != nil && time.Since(*c.EndedAt) < callSettleGrace && c.Summary == "" {
		return false
	}
	return true
}

func writeCall(w http.ResponseWriter, rc *http.ResponseController, version string, view any) error {
	data, err := json.Marshal(view)
	if err != nil {
		return fmt.Errorf("encode call: %w", err)
	}
	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := fmt.Fprintf(w, "id: %s\nevent: call\ndata: %s\n\n", version, data); err != nil {
		return err
	}
	return rc.Flush()
}
