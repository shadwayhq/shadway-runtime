package recipebind

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
)

type recordingChannel struct {
	got shadway.Execution
	res shadway.Result
}

func (c *recordingChannel) Execute(_ context.Context, ex shadway.Execution) (shadway.Result, error) {
	c.got = ex
	return c.res, nil
}

func TestWebsiteStepStartsABrowserRun(t *testing.T) {
	ch := &recordingChannel{res: shadway.Result{OK: true}}
	runs := websiteRuns{ch: ch}
	ref, err := runs.Launch(context.Background(), ChildRequest{
		ParentOperationID: "op_parent", TaskID: "mnd_1", Key: "op_parent:7",
		Objective: "Submit invoice INV-1 in Coupa", StartURL: "https://acme.coupahost.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	ex := ch.got
	if ref != "exec:mnd_1:op_parent:7" || ex.IdempotencyKey != ref || ex.ParentOperationID != "op_parent" ||
		ex.Action.Name != browser.ActionRun || ex.Action.Params["start_url"] != "https://acme.coupahost.com" ||
		ex.Action.Params["objective"] != "Submit invoice INV-1 in Coupa" {
		t.Fatalf("ref = %q, execution = %+v", ref, ex)
	}

	ch.res = shadway.Result{OK: false, Err: browser.ErrCodeInvalidURL}
	_, err = runs.Launch(context.Background(), ChildRequest{TaskID: "mnd_1", Key: "op_parent:8", StartURL: "ftp://x"})
	if recipe.CodeOf(err) != recipe.CodeBadInput {
		t.Fatalf("invalid start address = %v, want bad input", err)
	}
	if _, err := runs.Launch(context.Background(), ChildRequest{Key: "op_parent:9"}); recipe.CodeOf(err) != recipe.CodeBadInput {
		t.Fatalf("no task = %v, want bad input", err)
	}
}
