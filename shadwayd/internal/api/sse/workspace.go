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
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/eventview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// WorkspaceEventSource reads workspace events for the stream. Satisfied by
// service.WorkspaceEvents.
type WorkspaceEventSource interface {
	After(ctx context.Context, orgID, mode string, afterSeq int64, limit int32) ([]storage.WorkspaceEvent, error)
	Sequence(ctx context.Context, orgID, mode, id string) (int64, error)
	ResolveCursor(after string) (int64, error)
}

// ServeWorkspaceEvents streams workspace events (capabilities, connections,
// automations) in sequence order. It shares the connection caps, heartbeat,
// and shutdown signal of the mandate streams; only the table and the resume
// key differ, since workspace events carry their own per-workspace sequence.
func (h *Handler) ServeWorkspaceEvents(src WorkspaceEventSource) http.HandlerFunc {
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

		after, err := workspaceEventResume(ctx, src, p.OrgID, p.Mode, r)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		header := w.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		if err := rc.Flush(); err != nil {
			h.log.Error("sse: response writer cannot flush", "error", err)
			return
		}
		h.followWorkspaceEvents(ctx, w, rc, src, p.OrgID, p.Mode, after)
	}
}

// workspaceEventResume picks the resume point: after the Last-Event-ID event,
// else after the event the `after` cursor names, else the beginning.
func workspaceEventResume(ctx context.Context, src WorkspaceEventSource, orgID, mode string, r *http.Request) (int64, error) {
	if lastID := r.Header.Get("Last-Event-ID"); lastID != "" {
		seq, err := src.Sequence(ctx, orgID, mode, lastID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return 0, apierror.New(apierror.CodeInvalidParameter,
					"Last-Event-ID names no event of this workspace.").WithParam("Last-Event-ID")
			}
			return 0, apierror.Internal(err)
		}
		return seq, nil
	}
	if after := r.URL.Query().Get("after"); after != "" {
		seq, err := src.ResolveCursor(after)
		if err != nil {
			if errors.Is(err, service.ErrInvalidCursor) {
				return 0, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
			}
			return 0, apierror.Internal(err)
		}
		return seq, nil
	}
	return 0, nil
}

// followWorkspaceEvents drains, heartbeats, and polls exactly like runStream,
// over the workspace event table.
func (h *Handler) followWorkspaceEvents(ctx context.Context, w http.ResponseWriter, rc *http.ResponseController, src WorkspaceEventSource, orgID, mode string, after int64) {
	poll := time.NewTicker(h.poll)
	defer poll.Stop()
	lastActivity := time.Now()
	for {
		for {
			batch, err := src.After(ctx, orgID, mode, after, batchLimit)
			if err != nil {
				h.log.Error("sse: fetch workspace events", "org", orgID, "error", err)
				return
			}
			for _, ev := range batch {
				if err := writeWorkspaceEvent(w, rc, ev, mode); err != nil {
					h.log.Info("sse: client write failed, closing workspace stream", "org", orgID, "error", err)
					return
				}
				after = ev.Sequence
				lastActivity = time.Now()
			}
			if len(batch) < batchLimit {
				break
			}
		}
		if time.Since(lastActivity) >= h.heartbeat {
			if err := writeComment(w, rc); err != nil {
				return
			}
			lastActivity = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-h.stop:
			return
		case <-poll.C:
		}
	}
}

func writeWorkspaceEvent(w http.ResponseWriter, rc *http.ResponseController, ev storage.WorkspaceEvent, mode string) error {
	view, err := eventview.ProjectWorkspace(ev, mode)
	if err != nil {
		return fmt.Errorf("project workspace event %s: %w", ev.ID, err)
	}
	data, err := json.Marshal(view)
	if err != nil {
		return fmt.Errorf("encode workspace event %s: %w", ev.ID, err)
	}
	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := fmt.Fprintf(w, "id: %s\ndata: %s\n\n", ev.ID, data); err != nil {
		return err
	}
	return rc.Flush()
}
