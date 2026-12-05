package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Visit step states. A step is working while acts land on it, waiting while
// the run paused on it for a person, and done or failed once the run moved on
// or settled.
const (
	VisitStepWorking = "working"
	VisitStepDone    = "done"
	VisitStepFailed  = "failed"
	VisitStepWaiting = "waiting"
)

// BrowserVisitStep is one step of a website visit in a person's words.
type BrowserVisitStep struct {
	ID        string
	RunID     string
	Seq       int
	Text      string
	URL       string
	State     string
	Acts      int
	StartedAt time.Time
	EndedAt   *time.Time
}

// BrowserFrame is one stored, masked screenshot of a visit.
type BrowserFrame struct {
	ID        string
	RunID     string
	OrgID     string
	Mode      string
	Seq       int
	StepSeq   int
	URL       string
	Title     string
	ObjectKey string
	Width     int
	Height    int
	Bytes     int
	TakenAt   time.Time
	// RetainUntil is when retention deletes the frame's image and row.
	RetainUntil time.Time
}

// NewBrowserFrame is a frame to record after its image is stored.
type NewBrowserFrame struct {
	RunID     string
	OrgID     string
	Mode      string
	StepSeq   int
	URL       string
	Title     string
	ObjectKey string
	Width     int
	Height    int
	Bytes     int
	// RetainUntil is fixed when the frame is stored; see migration 0185.
	RetainUntil time.Time
}

// AppendBrowserVisitAct records one act under its step. An act described the
// same way as the step being worked on extends it; anything else closes that
// step as done and starts the next, so a visit reads as a few named steps
// rather than every click. It returns the step the act landed on.
func (s *Store) AppendBrowserVisitAct(ctx context.Context, run BrowserRun, text, url string) (BrowserVisitStep, error) {
	var out sqlcgen.BrowserVisitStep
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		last, err := q.LastBrowserVisitStep(ctx, run.ID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return fmt.Errorf("storage: last browser visit step %s: %w", run.ID, err)
		case last.State == VisitStepWorking && last.Text == text:
			if err := q.ExtendBrowserVisitStep(ctx, sqlcgen.ExtendBrowserVisitStepParams{ID: last.ID, Url: url}); err != nil {
				return fmt.Errorf("storage: extend browser visit step %s: %w", last.ID, err)
			}
			last.Acts++
			out = last
			return nil
		case last.State == VisitStepWorking || last.State == VisitStepWaiting:
			if err := q.EndBrowserVisitStep(ctx, sqlcgen.EndBrowserVisitStepParams{ID: last.ID, State: VisitStepDone}); err != nil {
				return fmt.Errorf("storage: end browser visit step %s: %w", last.ID, err)
			}
		}
		out, err = q.InsertBrowserVisitStep(ctx, sqlcgen.InsertBrowserVisitStepParams{
			ID: ids.New("bvs"), RunID: run.ID, OrgID: run.OrgID, Mode: run.Mode,
			Seq: last.Seq + 1, Text: text, Url: url,
		})
		if err != nil {
			return fmt.Errorf("storage: insert browser visit step %s: %w", run.ID, err)
		}
		return nil
	})
	if err != nil {
		return BrowserVisitStep{}, err
	}
	return visitStepFromRow(out), nil
}

// EndOpenBrowserVisitSteps closes the step a run left working, as state.
func (s *Store) EndOpenBrowserVisitSteps(ctx context.Context, runID, state string) error {
	if err := s.q.EndOpenBrowserVisitSteps(ctx, sqlcgen.EndOpenBrowserVisitStepsParams{RunID: runID, State: state}); err != nil {
		return fmt.Errorf("storage: end open browser visit steps %s: %w", runID, err)
	}
	return nil
}

// ReopenBrowserVisitStep resumes the step a run paused on for a person.
func (s *Store) ReopenBrowserVisitStep(ctx context.Context, runID string) error {
	if err := s.q.ReopenBrowserVisitStep(ctx, runID); err != nil {
		return fmt.Errorf("storage: reopen browser visit step %s: %w", runID, err)
	}
	return nil
}

// ListBrowserVisitSteps lists a run's steps in order.
func (s *Store) ListBrowserVisitSteps(ctx context.Context, runID string) ([]BrowserVisitStep, error) {
	rows, err := s.q.ListBrowserVisitSteps(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("storage: list browser visit steps %s: %w", runID, err)
	}
	out := make([]BrowserVisitStep, len(rows))
	for i, r := range rows {
		out[i] = visitStepFromRow(r)
	}
	return out, nil
}

// InsertBrowserFrame records a stored frame as the run's next one.
func (s *Store) InsertBrowserFrame(ctx context.Context, f NewBrowserFrame) (BrowserFrame, error) {
	row, err := s.q.InsertBrowserFrame(ctx, sqlcgen.InsertBrowserFrameParams{
		ID: ids.New("bfr"), RunID: f.RunID, OrgID: f.OrgID, Mode: f.Mode, StepSeq: int32(f.StepSeq),
		Url: f.URL, Title: f.Title, ObjectKey: f.ObjectKey,
		Width: int32(f.Width), Height: int32(f.Height), Bytes: int32(f.Bytes), RetainUntil: f.RetainUntil,
	})
	if err != nil {
		return BrowserFrame{}, fmt.Errorf("storage: insert browser frame %s: %w", f.RunID, err)
	}
	return frameFromRow(row), nil
}

// ListBrowserFrames lists a run's frames in order.
func (s *Store) ListBrowserFrames(ctx context.Context, runID string) ([]BrowserFrame, error) {
	rows, err := s.q.ListBrowserFrames(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("storage: list browser frames %s: %w", runID, err)
	}
	out := make([]BrowserFrame, len(rows))
	for i, r := range rows {
		out[i] = frameFromRow(r)
	}
	return out, nil
}

// CountBrowserFrames reports how many frames a run has stored.
func (s *Store) CountBrowserFrames(ctx context.Context, runID string) (int, error) {
	n, err := s.q.CountBrowserFrames(ctx, runID)
	if err != nil {
		return 0, fmt.Errorf("storage: count browser frames %s: %w", runID, err)
	}
	return int(n), nil
}

// ListExpiredBrowserFrames lists up to batch frames past their retention,
// oldest first.
func (s *Store) ListExpiredBrowserFrames(ctx context.Context, now time.Time, batch int) ([]BrowserFrame, error) {
	rows, err := s.q.ListExpiredBrowserFrames(ctx, sqlcgen.ListExpiredBrowserFramesParams{Now: now, Batch: int32(batch)})
	if err != nil {
		return nil, fmt.Errorf("storage: list expired browser frames: %w", err)
	}
	out := make([]BrowserFrame, len(rows))
	for i, r := range rows {
		out[i] = frameFromRow(r)
	}
	return out, nil
}

// DeleteBrowserFrame forgets a frame whose image is already deleted.
func (s *Store) DeleteBrowserFrame(ctx context.Context, id string) error {
	if err := s.q.DeleteBrowserFrame(ctx, id); err != nil {
		return fmt.Errorf("storage: delete browser frame %s: %w", id, err)
	}
	return nil
}

// LatestBrowserFrame returns a run's newest frame, or ErrNotFound.
func (s *Store) LatestBrowserFrame(ctx context.Context, runID string) (BrowserFrame, error) {
	row, err := s.q.LatestBrowserFrame(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return BrowserFrame{}, ErrNotFound
	}
	if err != nil {
		return BrowserFrame{}, fmt.Errorf("storage: latest browser frame %s: %w", runID, err)
	}
	return frameFromRow(row), nil
}

// BrowserRunVersion is a marker that changes whenever anything a run's stream
// shows changes: the run row, its steps, its frames, or its notes.
func (s *Store) BrowserRunVersion(ctx context.Context, runID string) (string, error) {
	v, err := s.q.BrowserRunVersion(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: browser run version %s: %w", runID, err)
	}
	return fmt.Sprintf("%d.%d.%d.%d.%d.%d.%d", v.UpdatedAt.UnixNano(), v.Steps, v.WorkingActs, v.Ended, v.Frames, v.Notes, v.NotesRead), nil
}

// BrowserRunNote is a note a person sent Shadway while it worked in a website.
type BrowserRunNote struct {
	ID          string
	RunID       string
	AuthorActor string
	Body        string
	CreatedAt   time.Time
	// DeliveredAt is when the browsing model first read it; nil until then.
	DeliveredAt *time.Time
}

// AddBrowserRunNote stores a person's note on a run.
func (s *Store) AddBrowserRunNote(ctx context.Context, run BrowserRun, actorID, body string) (BrowserRunNote, error) {
	row, err := s.q.InsertBrowserRunNote(ctx, sqlcgen.InsertBrowserRunNoteParams{
		ID: ids.New("bnote"), RunID: run.ID, OrgID: run.OrgID, Mode: run.Mode, AuthorActorID: actorID, Body: body,
	})
	if err != nil {
		return BrowserRunNote{}, fmt.Errorf("storage: add browser run note %s: %w", run.ID, err)
	}
	return noteFromRow(row), nil
}

// ListBrowserRunNotes returns a run's notes, oldest first.
func (s *Store) ListBrowserRunNotes(ctx context.Context, runID string) ([]BrowserRunNote, error) {
	rows, err := s.q.ListBrowserRunNotes(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("storage: list browser run notes %s: %w", runID, err)
	}
	out := make([]BrowserRunNote, len(rows))
	for i, r := range rows {
		out[i] = noteFromRow(r)
	}
	return out, nil
}

// MarkBrowserRunNotesDelivered stamps the notes a step carried to the model.
func (s *Store) MarkBrowserRunNotesDelivered(ctx context.Context, runID string, noteIDs []string) error {
	if len(noteIDs) == 0 {
		return nil
	}
	if err := s.q.MarkBrowserRunNotesDelivered(ctx, sqlcgen.MarkBrowserRunNotesDeliveredParams{RunID: runID, Ids: noteIDs}); err != nil {
		return fmt.Errorf("storage: mark browser run notes delivered %s: %w", runID, err)
	}
	return nil
}

func noteFromRow(r sqlcgen.BrowserRunNote) BrowserRunNote {
	return BrowserRunNote{
		ID: r.ID, RunID: r.RunID, AuthorActor: r.AuthorActorID, Body: r.Body, CreatedAt: r.CreatedAt, DeliveredAt: r.DeliveredAt,
	}
}

func visitStepFromRow(r sqlcgen.BrowserVisitStep) BrowserVisitStep {
	return BrowserVisitStep{
		ID: r.ID, RunID: r.RunID, Seq: int(r.Seq), Text: r.Text, URL: r.Url, State: r.State,
		Acts: int(r.Acts), StartedAt: r.StartedAt, EndedAt: r.EndedAt,
	}
}

func frameFromRow(r sqlcgen.BrowserFrame) BrowserFrame {
	return BrowserFrame{
		ID: r.ID, RunID: r.RunID, OrgID: r.OrgID, Mode: r.Mode, Seq: int(r.Seq), StepSeq: int(r.StepSeq),
		URL: r.Url, Title: r.Title, ObjectKey: r.ObjectKey,
		Width: int(r.Width), Height: int(r.Height), Bytes: int(r.Bytes), TakenAt: r.TakenAt,
		RetainUntil: r.RetainUntil,
	}
}
