package browserbind

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// Replay frames are the masked pictures Shadway keeps of a visit, one after
// each act that changed the page. Like the visit's steps they are for people,
// written best effort: a frame that fails to store is logged and the run goes
// on, because a missing picture must never fail work the person asked for.
const (
	// maxRunFrames bounds one run's frames. A long run keeps its first ones;
	// the steps still say what happened after.
	maxRunFrames = 300
	// frameRetention is how long a frame is kept until workspaces choose their
	// browser history retention (30, 90 or 365 days, as for calls).
	frameRetention = 90 * 24 * time.Hour
	// frameTimeout bounds taking and storing one frame, so a slow page or
	// bucket costs a step a few seconds at most.
	frameTimeout = 8 * time.Second
)

// keepFrame stores a picture of the page an act just left, under the step the
// act landed on. hash is the page's tree hash from that act's observation.
func (d *opRun) keepFrame(run storage.BrowserRun, hash string) {
	if d.o.frames == nil || d.o.pages == nil {
		return
	}
	// A page handled a protected value with no masking: no picture of it may
	// exist, the same rule that turns the live view off.
	if (run.Sensitive || d.sensitive) && !run.Masked {
		return
	}
	if hash != "" && hash == d.framedHash {
		return
	}
	if !d.framesLoaded {
		n, err := d.o.store.CountBrowserFrames(d.ctx, run.ID)
		if err != nil {
			d.o.logger.Warn("browserbind: count frames", "run", d.runID, "error", err)
			return
		}
		d.frames, d.framesLoaded = n, true
	}
	if d.frames >= maxRunFrames {
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, frameTimeout)
	defer cancel()
	f, err := d.o.pages.Frame(ctx, d.lease)
	if err != nil {
		// A dialog pausing the page is expected; the next act frames again.
		if !browser.IsDialogOpen(err) {
			d.o.logger.Warn("browserbind: take frame", "run", d.runID, "session", d.sessionID, "error", err)
		}
		return
	}
	if len(f.JPEG) == 0 {
		return
	}
	key := frameKey(run, ids.New("img"))
	if err := d.o.frames.Put(ctx, key, bytes.NewReader(f.JPEG), int64(len(f.JPEG)), "image/jpeg"); err != nil {
		d.o.logger.Warn("browserbind: store frame", "run", d.runID, "error", err)
		return
	}
	// The image goes first: a failed row leaves an object nothing points at,
	// which the bucket's age rule removes, never a row pointing at nothing.
	_, err = d.o.store.InsertBrowserFrame(d.ctx, storage.NewBrowserFrame{
		RunID: run.ID, OrgID: run.OrgID, Mode: run.Mode, StepSeq: d.stepSeq,
		URL: sanitizeURL(f.URL), Title: truncate(f.Title, 300), ObjectKey: key,
		Width: f.Width, Height: f.Height, Bytes: len(f.JPEG),
		RetainUntil: d.o.clock.Now().UTC().Add(frameRetention),
	})
	if err != nil {
		d.o.logger.Warn("browserbind: record frame", "run", d.runID, "error", err)
		return
	}
	d.frames++
	d.framedHash = hash
}

// frameKey names a frame's image in the bucket, partitioned by tenant and run
// so a workspace's frames can be found and removed together.
func frameKey(run storage.BrowserRun, name string) string {
	return "frames/" + run.OrgID + "/" + run.Mode + "/" + run.ID + "/" + name + ".jpg"
}

// Frame retention tuning. Frames age out in days, so a pass every few minutes
// keeps up with any volume a batch can delete.
const (
	frameExpireInterval = 5 * time.Minute
	frameExpireBatch    = 200
)

// FrameKeeper deletes replay frames once their retention ends: the image,
// then the row. It runs with the worker; Start launches the loop and Stop
// waits for it.
type FrameKeeper struct {
	gate    *workgate.Gate
	store   *storage.Store
	objects objectstore.Store
	clock   shadway.Clock
	log     *slog.Logger

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// NewFrameKeeper builds the keeper. A nil objects store keeps no frames, so
// there is nothing to delete.
func NewFrameKeeper(store *storage.Store, objects objectstore.Store, clock shadway.Clock, logger *slog.Logger) *FrameKeeper {
	if logger == nil {
		logger = slog.Default()
	}
	return &FrameKeeper{
		store: store, objects: objects, clock: clock, log: logger,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// UseGate makes the keeper stand down while a newer deploy owns the work.
func (k *FrameKeeper) UseGate(g *workgate.Gate) { k.gate = g }

// Start launches the retention loop.
func (k *FrameKeeper) Start() { go k.run() }

// Stop signals the loop and waits for it to exit. Safe to call more than once.
func (k *FrameKeeper) Stop() {
	k.stopOnce.Do(func() { close(k.stop) })
	<-k.done
}

func (k *FrameKeeper) run() {
	defer close(k.done)
	ticker := time.NewTicker(frameExpireInterval)
	defer ticker.Stop()
	for {
		select {
		case <-k.stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), frameExpireInterval)
			k.Pass(ctx)
			cancel()
		}
	}
}

// Pass deletes one batch of frames past their retention.
func (k *FrameKeeper) Pass(ctx context.Context) {
	if k.objects == nil || !k.gate.Open() {
		return
	}
	frames, err := k.store.ListExpiredBrowserFrames(ctx, k.clock.Now().UTC(), frameExpireBatch)
	if err != nil {
		k.log.ErrorContext(ctx, "browserbind: list expired frames", "err", err)
		return
	}
	for _, f := range frames {
		if err := k.objects.Delete(ctx, f.ObjectKey); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			k.log.ErrorContext(ctx, "browserbind: delete expired frame", "frame", f.ID, "err", err)
			continue
		}
		if err := k.store.DeleteBrowserFrame(ctx, f.ID); err != nil {
			k.log.ErrorContext(ctx, "browserbind: forget expired frame", "frame", f.ID, "err", err)
		}
	}
}
