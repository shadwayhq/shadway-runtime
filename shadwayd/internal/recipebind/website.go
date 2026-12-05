package recipebind

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// WebsiteRuns starts a Use-a-website step as a browser run: the same
// browser.run a job starts when it uses a website, placed as a child of the
// firing so its end wakes the firing. The run's own steps are judged by the
// browser driver under the job's authority, so a website step adds no
// authority of its own. ch is the channel browser.run is bound to; nil means
// browsing is not set up on this deployment.
func WebsiteRuns(ch shadway.Channel, store *storage.Store) ChildLauncher {
	if ch == nil || store == nil {
		return nil
	}
	return websiteRuns{ch: ch, store: store}
}

type websiteRuns struct {
	ch    shadway.Channel
	store *storage.Store
}

// Launch places the run. Its key is shaped like the agent loop's execution
// key ("exec:{task}:{firing}:{seq}"), which is how the browser run finds its
// task, and is stable for the step, so a replay finds the run it placed.
func (w websiteRuns) Launch(ctx context.Context, req ChildRequest) (string, error) {
	firing, seq, ok := strings.Cut(req.Key, ":")
	if !ok || req.TaskID == "" {
		return "", recipe.Errorf(recipe.CodeBadInput, "The website step has no job to run under.")
	}
	key := "exec:" + req.TaskID + ":" + firing + ":" + seq
	res, err := w.ch.Execute(ctx, shadway.Execution{
		Action: shadway.Action{Name: browser.ActionRun, Params: map[string]any{
			"objective": req.Objective, "start_url": req.StartURL,
		}},
		IdempotencyKey: key, ParentOperationID: req.ParentOperationID,
	})
	if err != nil {
		return "", err
	}
	if !res.OK {
		code := recipe.CodeRejected
		if res.Err == browser.ErrCodeInvalidURL {
			code = recipe.CodeBadInput
		}
		return "", recipe.Errorf(code, "The website run could not start (%s).", res.Err)
	}
	return key, nil
}

// Status reads where the run stands from its operation and run record.
func (w websiteRuns) Status(ctx context.Context, ref string) (ChildStatus, error) {
	op, err := w.store.GetOperationByExecutionKey(ctx, ref)
	if err != nil {
		return ChildStatus{}, err
	}
	if !storage.OperationTerminal(op.Status) {
		return ChildStatus{}, nil
	}
	summary := op.ProgressSummary
	run, err := w.store.GetBrowserRun(ctx, ref)
	switch {
	case err == nil && run.ResultSummary != "":
		summary = run.ResultSummary
	case err != nil && !errors.Is(err, storage.ErrNotFound):
		return ChildStatus{}, err
	}
	st := ChildStatus{Done: true, Summary: summary, Outputs: map[string]any{"summary": summary}}
	switch op.Status {
	case storage.OpCompleted:
	case storage.OpIndeterminate:
		st.Code = recipe.CodeUnknownOutcome
	default:
		st.Code = recipe.CodeRejected
		if op.ErrorCode == string(recipe.CodeUnavailable) {
			st.Code = recipe.CodeUnavailable
		}
		if st.Summary == "" {
			st.Summary = fmt.Sprintf("The website run ended %s.", op.Status)
		}
	}
	return st, nil
}
