package service

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// frameURLTTL is how long a frame's link works. A replay page re-reads the
// visit for fresh links, so this only needs to outlast one look at it.
const frameURLTTL = 15 * time.Minute

// ErrBrowserFramesUnavailable: the deployment keeps no replay frames.
var ErrBrowserFramesUnavailable = errors.New("service: browser frames unavailable")

// BrowserFrame is a stored frame with a short-lived link to its image. The
// bucket key never leaves the service.
type BrowserFrame struct {
	Frame    storage.BrowserFrame
	ImageURL string
}

// Frames lists a run's frames in order, each with a fresh link. A run with no
// frames lists none; that includes a run that handled a protected value on an
// unmasked page, which never stored any.
func (s *BrowserRuns) Frames(ctx context.Context, orgID, mode, id string) ([]BrowserFrame, error) {
	run, err := s.Get(ctx, orgID, mode, id)
	if err != nil {
		return nil, err
	}
	if s.frames == nil {
		return nil, ErrBrowserFramesUnavailable
	}
	rows, err := s.store.ListBrowserFrames(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	out := make([]BrowserFrame, len(rows))
	for i, f := range rows {
		if out[i], err = s.frameView(ctx, f); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *BrowserRuns) frameView(ctx context.Context, f storage.BrowserFrame) (BrowserFrame, error) {
	u, err := s.frames.SignedURL(ctx, f.ObjectKey, frameURLTTL, "")
	if err != nil {
		return BrowserFrame{}, fmt.Errorf("service: sign frame %s: %w", f.ID, err)
	}
	return BrowserFrame{Frame: f, ImageURL: u}, nil
}

// ReplayArchive is a run's replay ready to write as a zip. Reading the rows
// happens up front, so a missing run or a deployment without frames is an
// error before any byte of the archive is sent.
type ReplayArchive struct {
	s      *BrowserRuns
	run    storage.BrowserRun
	steps  []storage.BrowserVisitStep
	frames []storage.BrowserFrame
}

// ReplayArchive reads what a run's replay archive holds.
func (s *BrowserRuns) ReplayArchive(ctx context.Context, orgID, mode, id string) (ReplayArchive, error) {
	run, err := s.Get(ctx, orgID, mode, id)
	if err != nil {
		return ReplayArchive{}, err
	}
	if s.frames == nil {
		return ReplayArchive{}, ErrBrowserFramesUnavailable
	}
	steps, err := s.store.ListBrowserVisitSteps(ctx, run.ID)
	if err != nil {
		return ReplayArchive{}, err
	}
	frames, err := s.store.ListBrowserFrames(ctx, run.ID)
	if err != nil {
		return ReplayArchive{}, err
	}
	return ReplayArchive{s: s, run: run, steps: steps, frames: frames}, nil
}

// Filename is what the archive is saved as.
func (a ReplayArchive) Filename() string { return a.run.ID + "-replay.zip" }

// Write streams the archive: steps.txt with the visit's steps in order, then
// each frame as frames/NNN.jpg, named by its place in the visit. Nothing is
// held in memory beyond one copy buffer. A frame retention deleted between
// reading the rows and writing is left out.
func (a ReplayArchive) Write(ctx context.Context, w io.Writer) error {
	zw := zip.NewWriter(w)
	sw, err := zw.Create("steps.txt")
	if err != nil {
		return fmt.Errorf("service: replay archive %s: %w", a.run.ID, err)
	}
	if _, err := io.WriteString(sw, stepsText(a.run, a.steps, a.frames)); err != nil {
		return fmt.Errorf("service: replay archive %s: %w", a.run.ID, err)
	}
	for _, f := range a.frames {
		if err := a.s.addFrame(ctx, zw, f); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("service: replay archive %s: %w", a.run.ID, err)
	}
	return nil
}

func (s *BrowserRuns) addFrame(ctx context.Context, zw *zip.Writer, f storage.BrowserFrame) error {
	obj, err := s.frames.Get(ctx, f.ObjectKey)
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("service: read frame %s: %w", f.ID, err)
	}
	defer obj.Body.Close()
	// JPEGs are already compressed; storing them saves the CPU for nothing.
	fw, err := zw.CreateHeader(&zip.FileHeader{Name: frameFileName(f), Method: zip.Store, Modified: f.TakenAt})
	if err != nil {
		return fmt.Errorf("service: replay archive frame %s: %w", f.ID, err)
	}
	if _, err := io.Copy(fw, obj.Body); err != nil {
		return fmt.Errorf("service: replay archive frame %s: %w", f.ID, err)
	}
	return nil
}

func frameFileName(f storage.BrowserFrame) string {
	return fmt.Sprintf("frames/%03d.jpg", f.Seq)
}

// stepsText is the archive's index: what the visit set out to do, then each
// step with the frames taken during it. Step text is model-written and page
// titles are web content; both are plain text here.
func stepsText(run storage.BrowserRun, steps []storage.BrowserVisitStep, frames []storage.BrowserFrame) string {
	byStep := make(map[int][]string, len(steps))
	for _, f := range frames {
		byStep[f.StepSeq] = append(byStep[f.StepSeq], frameFileName(f))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Objective: %s\n", oneLine(run.Objective))
	if run.StartedAt != nil {
		fmt.Fprintf(&b, "Started: %s\n", run.StartedAt.UTC().Format(time.RFC3339))
	}
	if run.FinishedAt != nil {
		fmt.Fprintf(&b, "Finished: %s\n", run.FinishedAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("\n")
	for _, st := range steps {
		fmt.Fprintf(&b, "%d. %s (%s)\n", st.Seq, oneLine(st.Text), st.State)
		if st.URL != "" {
			fmt.Fprintf(&b, "   %s\n", st.URL)
		}
		for _, name := range byStep[st.Seq] {
			fmt.Fprintf(&b, "   %s\n", name)
		}
	}
	return b.String()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
