package handlers

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) GetBrowserRun(ctx context.Context, req gen.GetBrowserRunRequestObject) (gen.GetBrowserRunResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	run, err := s.browserRuns.Get(ctx, p.OrgID, p.Mode, req.BrowserRun)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such browser run.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetBrowserRun200JSONResponse{BrowserRunResponseJSONResponse: gen.BrowserRunResponseJSONResponse{Body: browserRunView(run)}}, nil
}

func (s *Server) CancelBrowserRun(ctx context.Context, req gen.CancelBrowserRunRequestObject) (gen.CancelBrowserRunResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	run, err := s.browserRuns.Cancel(ctx, p.OrgID, p.Mode, req.BrowserRun)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such browser run.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.CancelBrowserRun200JSONResponse{BrowserRunResponseJSONResponse: gen.BrowserRunResponseJSONResponse{Body: browserRunView(run)}}, nil
}

func (s *Server) ListMandateBrowserRuns(ctx context.Context, req gen.ListMandateBrowserRunsRequestObject) (gen.ListMandateBrowserRunsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.browserRuns.ListForMandate(ctx, p.OrgID, p.Mode, req.MandateId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.BrowserRun, len(page.Runs))
	for i, run := range page.Runs {
		data[i] = browserRunView(run)
	}
	return gen.ListMandateBrowserRuns200JSONResponse{BrowserRunListResponseJSONResponse: gen.BrowserRunListResponseJSONResponse{
		Body: gen.BrowserRunList{Object: gen.BrowserRunListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// GetBrowserRunLiveView hands out a bearer view URL, so it logs who took one
// (never the URL) for the trail an incident would need.
func (s *Server) GetBrowserRunLiveView(ctx context.Context, req gen.GetBrowserRunLiveViewRequestObject) (gen.GetBrowserRunLiveViewResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	view, err := s.browserRuns.LiveView(ctx, p.OrgID, p.Mode, req.BrowserRun)
	if err != nil {
		return nil, browserViewError(err)
	}
	slog.InfoContext(ctx, "browser live view opened", "browser_run", req.BrowserRun, "org_id", p.OrgID, "actor_id", p.ActorID)
	return gen.GetBrowserRunLiveView200JSONResponse{BrowserLiveViewResponseJSONResponse: gen.BrowserLiveViewResponseJSONResponse{
		Body: gen.BrowserLiveView{
			Object: gen.BrowserLiveViewObjectBrowserLiveView, BrowserRun: req.BrowserRun, Url: view.URL, Interactive: false,
		},
	}}, nil
}

// GetBrowserRunVisit returns the run as a website visit. Like the live view
// it can hand out a bearer view URL, so it logs who read one.
func (s *Server) GetBrowserRunVisit(ctx context.Context, req gen.GetBrowserRunVisitRequestObject) (gen.GetBrowserRunVisitResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	v, err := s.browserRuns.Visit(ctx, p.OrgID, p.Mode, req.BrowserRun, nil)
	if err != nil {
		return nil, browserViewError(err)
	}
	if v.Live != nil {
		slog.InfoContext(ctx, "browser live view opened", "browser_run", req.BrowserRun, "org_id", p.OrgID, "actor_id", p.ActorID)
	}
	return gen.GetBrowserRunVisit200JSONResponse{Body: BrowserVisitView(v)}, nil
}

// BrowserVisitView projects a visit onto the wire, for the REST read and the
// run's stream alike.
func BrowserVisitView(v service.BrowserVisit) gen.BrowserVisit {
	out := gen.BrowserVisit{
		Object:     gen.BrowserVisitObjectBrowserVisit,
		BrowserRun: browserRunView(v.Run),
		LiveState:  gen.BrowserVisitLiveState(v.LiveState()),
		Steps:      make([]gen.BrowserVisitStep, len(v.Steps)),
	}
	for i, st := range v.Steps {
		step := gen.BrowserVisitStep{
			Seq: st.Seq, Text: st.Text, State: gen.BrowserVisitStepState(st.State),
			StartedAt: st.StartedAt, EndedAt: st.EndedAt,
		}
		if st.URL != "" {
			step.Url = ptr(st.URL)
		}
		out.Steps[i] = step
	}
	if v.Live != nil {
		out.LiveView = &gen.BrowserVisitLiveView{Url: v.Live.URL, Interactive: false, Session: v.LiveSession}
	}
	out.FrameCount = v.FrameCount
	if f := v.LatestFrame; f != nil {
		frame := browserFrameView(*f)
		out.LatestFrame = &frame
	}
	out.Notes = make([]gen.BrowserRunNote, len(v.Notes))
	for i, n := range v.Notes {
		out.Notes[i] = browserNoteView(n)
	}
	return out
}

func (s *Server) CreateBrowserRunNote(ctx context.Context, req gen.CreateBrowserRunNoteRequestObject) (gen.CreateBrowserRunNoteResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "A note is required.").WithParam("body")
	}
	note, err := s.browserRuns.AddNote(ctx, p.OrgID, p.Mode, p.ActorID, req.BrowserRun, req.Body.Body)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil, apierror.New(apierror.CodeResourceMissing, "No such browser run.")
	case errors.Is(err, service.ErrCallNoteInvalid):
		return nil, apierror.New(apierror.CodeInvalidParameter, "A note must be 1 to 500 characters.").WithParam("body")
	case errors.Is(err, service.ErrBrowserRunEnded):
		return nil, apierror.New(apierror.CodeInvalidState, "Shadway has finished on this website, so it can't read a note now.")
	case err != nil:
		return nil, apierror.Internal(err)
	}
	return gen.CreateBrowserRunNote200JSONResponse{BrowserRunNoteResponseJSONResponse: gen.BrowserRunNoteResponseJSONResponse{Body: browserNoteView(note)}}, nil
}

func browserNoteView(n storage.BrowserRunNote) gen.BrowserRunNote {
	return gen.BrowserRunNote{
		Id: n.ID, Object: gen.BrowserRunNoteObjectBrowserRunNote, BrowserRun: n.RunID, Author: n.AuthorActor,
		Body: n.Body, CreatedAt: n.CreatedAt, Read: n.DeliveredAt != nil,
	}
}

func (s *Server) GetBrowserRunFrames(ctx context.Context, req gen.GetBrowserRunFramesRequestObject) (gen.GetBrowserRunFramesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	frames, err := s.browserRuns.Frames(ctx, p.OrgID, p.Mode, req.BrowserRun)
	if err != nil {
		return nil, browserViewError(err)
	}
	data := make([]gen.BrowserFrame, len(frames))
	for i, f := range frames {
		data[i] = browserFrameView(f)
	}
	return gen.GetBrowserRunFrames200JSONResponse{Body: gen.BrowserFrames{
		Object: gen.BrowserFramesObjectBrowserFrames, BrowserRun: req.BrowserRun, Frames: data,
	}}, nil
}

// DownloadBrowserRunReplay streams the zip as it is built. The archive is
// written into a pipe the response copies from; the response closes the
// reading end when it stops, whether finished or cut off by the client,
// which ends the writer too.
func (s *Server) DownloadBrowserRunReplay(ctx context.Context, req gen.DownloadBrowserRunReplayRequestObject) (gen.DownloadBrowserRunReplayResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	archive, err := s.browserRuns.ReplayArchive(ctx, p.OrgID, p.Mode, req.BrowserRun)
	if err != nil {
		return nil, browserViewError(err)
	}
	pr, pw := io.Pipe()
	go func() {
		err := archive.Write(ctx, pw)
		if err != nil {
			slog.WarnContext(ctx, "browser replay archive", "browser_run", req.BrowserRun, "err", err)
		}
		pw.CloseWithError(err)
	}()
	disposition := `attachment; filename="` + archive.Filename() + `"`
	return gen.DownloadBrowserRunReplay200ApplicationzipResponse{
		Body: pr, Headers: gen.DownloadBrowserRunReplay200ResponseHeaders{ContentDisposition: &disposition},
	}, nil
}

func browserFrameView(f service.BrowserFrame) gen.BrowserFrame {
	out := gen.BrowserFrame{
		Seq: f.Frame.Seq, StepSeq: f.Frame.StepSeq, ImageUrl: f.ImageURL,
		Width: f.Frame.Width, Height: f.Frame.Height, TakenAt: f.Frame.TakenAt,
	}
	if f.Frame.URL != "" {
		out.Url = ptr(f.Frame.URL)
	}
	if f.Frame.Title != "" {
		out.Title = ptr(f.Frame.Title)
	}
	return out
}

func (s *Server) GetBrowserRunReplay(ctx context.Context, req gen.GetBrowserRunReplayRequestObject) (gen.GetBrowserRunReplayResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	rec, err := s.browserRuns.Replay(ctx, p.OrgID, p.Mode, req.BrowserRun)
	if err != nil {
		return nil, browserViewError(err)
	}
	return gen.GetBrowserRunReplay200JSONResponse{BrowserReplayResponseJSONResponse: gen.BrowserReplayResponseJSONResponse{
		Body: gen.BrowserReplay{
			Object: gen.BrowserReplayObjectBrowserReplay, BrowserRun: req.BrowserRun,
			ContentType: gen.ApplicationvndAppleMpegurl, Playlist: string(rec.Playlist),
		},
	}}, nil
}

// browserViewError maps the live view and replay refusals onto the wire. A
// sensitive run reads as a state, not a permission problem: nobody may see it.
func browserViewError(err error) error {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such browser run, or it has no replay.")
	case errors.Is(err, service.ErrBrowserRunSensitive):
		return apierror.New(apierror.CodeInvalidState, "This run handled private information, so its screen is not shown.")
	case errors.Is(err, service.ErrBrowserRunNotLive):
		return apierror.New(apierror.CodeInvalidState, "This run's browser is not running.")
	case errors.Is(err, service.ErrBrowserRunNotFinished):
		return apierror.New(apierror.CodeInvalidState, "This run is still going. Its replay is available once it finishes.")
	case errors.Is(err, service.ErrBrowserViewUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Browser viewing is not available on this deployment.")
	case errors.Is(err, service.ErrBrowserFramesUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "This deployment keeps no browser replay frames.")
	default:
		return apierror.Internal(err)
	}
}

// browserRunView projects the stored run onto the wire. The internal
// session_replay_ref never appears: replay existence surfaces only as the
// boolean, and access goes through the platform.
func browserRunView(run storage.BrowserRun) gen.BrowserRun {
	out := gen.BrowserRun{
		Id:              run.ID,
		Object:          gen.BrowserRunObjectBrowserRun,
		Status:          gen.BrowserRunStatus(run.Status),
		Objective:       run.Objective,
		StartUrl:        run.StartURL,
		StepsTaken:      run.StepsTaken,
		SessionCount:    run.SessionCount,
		ReplayAvailable: service.ReplayAvailable(run),
		CreatedAt:       run.CreatedAt,
		Livemode:        run.Mode == "live",
		StartedAt:       run.StartedAt,
		FinishedAt:      run.FinishedAt,
	}
	if run.TaskID != "" {
		out.Mandate = ptr(run.TaskID)
	}
	if run.CurrentURL != "" {
		out.CurrentUrl = ptr(run.CurrentURL)
	}
	if run.ResultSummary != "" {
		out.ResultSummary = ptr(run.ResultSummary)
	}
	if run.ErrorCode != "" {
		out.ErrorCode = ptr(run.ErrorCode)
	}
	if run.PageTitle != "" {
		out.PageTitle = ptr(run.PageTitle)
	}
	return out
}
