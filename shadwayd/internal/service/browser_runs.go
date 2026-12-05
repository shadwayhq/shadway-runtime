package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// BrowserRuns is the use-case layer behind the /v1/browser_runs endpoints:
// read a run's current state and request a cancel. Both answer from storage —
// the runtime maintains the run; the API never touches the vendor. Cancel is
// deliberately store-only so a human can stop a run even when no runner is
// alive to hear about it: the stamp is durable and the next holder observes it.
//
// The live view and replay are the exception: they read the vendor, through
// viewer, which is nil when the deployment has no browser provider.
type BrowserRuns struct {
	store  *storage.Store
	viewer browser.Viewer
	// frames is the replay frames bucket, nil when frames are not kept.
	frames objectstore.Store
	// ops stops a run driven as an operation; nil where no operation runtime
	// is configured.
	ops OperationCanceler
}

// OperationCanceler stops one operation by its id.
type OperationCanceler interface {
	Cancel(ctx context.Context, id string) (storage.Operation, error)
}

// Errors the live view and replay report beyond not-found.
var (
	// ErrBrowserRunNotLive: the run has no browser session running now.
	ErrBrowserRunNotLive = errors.New("service: browser run is not live")
	// ErrBrowserRunEnded: the run has settled, so nothing reads a note now.
	ErrBrowserRunEnded = errors.New("service: browser run has ended")
	// ErrBrowserRunNotFinished: the run is still going, so its recording is
	// incomplete.
	ErrBrowserRunNotFinished = errors.New("service: browser run has not finished")
	// ErrBrowserRunSensitive: the run handled a protected value, so its screen
	// may show it. Sticky for the run's life, like the flag it reads.
	ErrBrowserRunSensitive = errors.New("service: browser run handled a protected value")
	// ErrBrowserViewUnavailable: the deployment cannot show browser sessions.
	ErrBrowserViewUnavailable = errors.New("service: browser viewing unavailable")
)

// NewBrowserRuns builds the service. viewer, frames and ops may be nil.
func NewBrowserRuns(store *storage.Store, viewer browser.Viewer, frames objectstore.Store, ops OperationCanceler) *BrowserRuns {
	return &BrowserRuns{store: store, viewer: viewer, frames: frames, ops: ops}
}

// BrowserRunPage is one page of a mandate's runs.
type BrowserRunPage struct {
	Runs       []storage.BrowserRun
	HasMore    bool
	NextCursor string
}

// ListForMandate returns a page of the runs a mandate started, newest first.
// A mandate of another tenant lists nothing.
func (s *BrowserRuns) ListForMandate(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (BrowserRunPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return BrowserRunPage{}, err
	}
	rows, err := s.store.ListBrowserRunsByMandate(ctx, orgID, mode, mandateID, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return BrowserRunPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(r storage.BrowserRun) (time.Time, string) {
		return r.CreatedAt, r.ID
	})
	return BrowserRunPage{Runs: page, HasMore: hasMore, NextCursor: next}, nil
}

// LiveView returns a watch-only view of a running run. The view is the
// vendor's video of the real screen, so it may be shown only when nothing
// private can be on it: either the run never handled a protected value, or
// the page was drawn with private values hidden (masked runs).
func (s *BrowserRuns) LiveView(ctx context.Context, orgID, mode, id string) (browser.LiveView, error) {
	run, err := s.Get(ctx, orgID, mode, id)
	if err != nil {
		return browser.LiveView{}, err
	}
	return s.liveView(ctx, run)
}

func (s *BrowserRuns) liveView(ctx context.Context, run storage.BrowserRun) (browser.LiveView, error) {
	if s.viewer == nil {
		return browser.LiveView{}, ErrBrowserViewUnavailable
	}
	if run.Sensitive && !run.Masked {
		return browser.LiveView{}, ErrBrowserRunSensitive
	}
	if run.Status != "running" || run.ProviderSessionID == "" {
		return browser.LiveView{}, ErrBrowserRunNotLive
	}
	view, err := s.viewer.LiveView(ctx, run.ProviderSessionID)
	if errors.Is(err, browser.ErrNotLive) {
		return browser.LiveView{}, ErrBrowserRunNotLive
	}
	return view, err
}

// Live states: why a visit's live view is what it is.
const (
	LiveStateLive       = "live"
	LiveStateConnecting = "connecting"
	LiveStatePrivate    = "private"
	LiveStateClosed     = "closed"
)

// BrowserVisit is a run as a person following it sees it.
type BrowserVisit struct {
	Run   storage.BrowserRun
	Steps []storage.BrowserVisitStep
	// Live is the view of the run's current session, nil while none can be
	// shown; LiveSession is the session_count it belongs to.
	Live        *browser.LiveView
	LiveSession int
	// LatestFrame is the newest stored frame, nil before the first or when
	// the deployment cannot serve frames.
	LatestFrame *BrowserFrame
	// FrameCount is how many frames the visit has stored.
	FrameCount int
	// Notes are what people told Shadway during the visit, oldest first.
	Notes []storage.BrowserRunNote
}

// LiveState says why the visit's live view is what it is, so a viewer can
// tell a run that is private from one that is moving to a new session.
func (v BrowserVisit) LiveState() string {
	switch {
	case v.Live != nil:
		return LiveStateLive
	case v.Run.Sensitive && !v.Run.Masked:
		return LiveStatePrivate
	case v.Run.Status == storage.BrowserRunQueued, v.Run.Status == storage.BrowserRunStarting, v.Run.Status == storage.BrowserRunRunning:
		return LiveStateConnecting
	default:
		return LiveStateClosed
	}
}

// LiveCache remembers the live view of one vendor session, so a stream that
// re-reads a visit on every change asks the vendor only when the session
// changes. The zero value is empty; nil means always ask.
type LiveCache struct {
	sessionID string
	view      *browser.LiveView
}

// Visit reads a run with its steps, live view, and newest frame.
func (s *BrowserRuns) Visit(ctx context.Context, orgID, mode, id string, cache *LiveCache) (BrowserVisit, error) {
	run, err := s.Get(ctx, orgID, mode, id)
	if err != nil {
		return BrowserVisit{}, err
	}
	steps, err := s.store.ListBrowserVisitSteps(ctx, run.ID)
	if err != nil {
		return BrowserVisit{}, err
	}
	notes, err := s.store.ListBrowserRunNotes(ctx, run.ID)
	if err != nil {
		return BrowserVisit{}, err
	}
	out := BrowserVisit{Run: run, Steps: steps, LiveSession: run.SessionCount, Notes: notes}
	switch frame, err := s.store.LatestBrowserFrame(ctx, run.ID); {
	case err == nil:
		out.FrameCount = frame.Seq
		if s.frames != nil {
			view, err := s.frameView(ctx, frame)
			if err != nil {
				return BrowserVisit{}, err
			}
			out.LatestFrame = &view
		}
	case !errors.Is(err, storage.ErrNotFound):
		return BrowserVisit{}, err
	}
	out.Live, err = s.cachedLiveView(ctx, run, cache)
	if err != nil {
		return BrowserVisit{}, err
	}
	return out, nil
}

// AddNote passes Shadway a note while it works in a website, such as "use Jun
// as his preferred name everywhere". The browsing model reads it before its
// next step. A run that has settled takes no notes; one paused for an answer
// does, and reads them when it picks up again.
func (s *BrowserRuns) AddNote(ctx context.Context, orgID, mode, actorID, id, body string) (storage.BrowserRunNote, error) {
	body = strings.TrimSpace(body)
	if body == "" || len([]rune(body)) > maxNoteLength {
		return storage.BrowserRunNote{}, ErrCallNoteInvalid
	}
	run, err := s.Get(ctx, orgID, mode, id)
	if err != nil {
		return storage.BrowserRunNote{}, err
	}
	switch run.Status {
	case storage.BrowserRunQueued, storage.BrowserRunStarting, storage.BrowserRunRunning, storage.BrowserRunWaitingInput:
	default:
		return storage.BrowserRunNote{}, ErrBrowserRunEnded
	}
	return s.store.AddBrowserRunNote(ctx, run, actorID, body)
}

// cachedLiveView is liveView behind the cache. A run that cannot be shown
// right now has no view; that is a state, not an error.
func (s *BrowserRuns) cachedLiveView(ctx context.Context, run storage.BrowserRun, cache *LiveCache) (*browser.LiveView, error) {
	key := run.ProviderSessionID + "|" + run.Status
	if cache != nil && cache.sessionID == key && (cache.view != nil || run.Status != "running") {
		return cache.view, nil
	}
	view, err := s.liveView(ctx, run)
	var out *browser.LiveView
	switch {
	case err == nil:
		out = &view
	case errors.Is(err, ErrBrowserRunNotLive), errors.Is(err, ErrBrowserRunSensitive), errors.Is(err, ErrBrowserViewUnavailable):
	default:
		return nil, err
	}
	if cache != nil {
		cache.sessionID, cache.view = key, out
	}
	return out, nil
}

// Version is the cheap change marker a run's stream compares before reading
// the whole visit.
func (s *BrowserRuns) Version(ctx context.Context, orgID, mode, id string) (string, error) {
	if _, err := s.Get(ctx, orgID, mode, id); err != nil {
		return "", err
	}
	return s.store.BrowserRunVersion(ctx, id)
}

// Replay returns a finished run's recording. A run that handled a protected
// value has none, for the same reason it has no live view.
func (s *BrowserRuns) Replay(ctx context.Context, orgID, mode, id string) (browser.Recording, error) {
	run, err := s.Get(ctx, orgID, mode, id)
	if err != nil {
		return browser.Recording{}, err
	}
	if s.viewer == nil {
		return browser.Recording{}, ErrBrowserViewUnavailable
	}
	if !replayable(run) {
		if run.FinishedAt == nil && !run.Sensitive && run.ProviderSessionID != "" {
			return browser.Recording{}, ErrBrowserRunNotFinished
		}
		return browser.Recording{}, storage.ErrNotFound
	}
	rec, err := s.viewer.Recording(ctx, run.ProviderSessionID)
	if errors.Is(err, browser.ErrNoRecording) {
		return browser.Recording{}, storage.ErrNotFound
	}
	return rec, err
}

// replayable reports whether a run's recording may be retrieved: it had a
// session, that session has ended, and nothing protected crossed its screen.
func replayable(run storage.BrowserRun) bool {
	return run.ProviderSessionID != "" && run.FinishedAt != nil && !run.Sensitive
}

// ReplayAvailable is the public replay_available: whether Replay would serve
// a recording, as far as the runtime can tell without asking the vendor.
func ReplayAvailable(run storage.BrowserRun) bool { return replayable(run) }

// Get reads one run within a tenant scope. A run belonging to another tenant
// is indistinguishable from an absent one.
func (s *BrowserRuns) Get(ctx context.Context, orgID, mode, id string) (storage.BrowserRun, error) {
	run, err := s.store.GetBrowserRunByID(ctx, id)
	if err != nil {
		return storage.BrowserRun{}, err
	}
	if run.OrgID != orgID || run.Mode != mode {
		return storage.BrowserRun{}, storage.ErrNotFound
	}
	return run, nil
}

// Cancel stamps a cancel request on a live run and returns the run's current
// state; a settled run is returned unchanged. Idempotent.
func (s *BrowserRuns) Cancel(ctx context.Context, orgID, mode, id string) (storage.BrowserRun, error) {
	run, err := s.Get(ctx, orgID, mode, id)
	if err != nil {
		return storage.BrowserRun{}, err
	}
	// A run driven as an operation watches only its operation's cancel stamp;
	// stamping the run row alone left it browsing. Runs from the older runner
	// have no operation and still read the row.
	if s.ops != nil {
		op, err := s.store.GetOperationByExecutionKey(ctx, run.OperationID)
		switch {
		case err == nil:
			if _, err := s.ops.Cancel(ctx, op.ID); err != nil {
				return storage.BrowserRun{}, err
			}
			return s.store.GetBrowserRun(ctx, run.OperationID)
		case !errors.Is(err, storage.ErrNotFound):
			return storage.BrowserRun{}, err
		}
	}
	return s.store.RequestBrowserRunCancel(ctx, run.OperationID)
}
