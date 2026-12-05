package threads

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/agent"
)

func TestTheThreadShowsItsJobsProgress(t *testing.T) {
	model := &narrationModel{say: func(context.Context) (string, error) { return narrateSkip, nil }}
	f := newFixture(t, model.plan)
	threadID, mandateID := f.liveThread()

	before, err := f.svc.Get(f.ctx, f.p, threadID)
	if err != nil {
		t.Fatal(err)
	}
	if before.Job == nil || before.Job.Mandate != mandateID || before.Job.Total != 0 {
		t.Fatalf("job before planning = %+v, want the job with no items yet", before.Job)
	}
	st := agent.State{Status: agent.StatusRunning, Plan: agent.WorkPlan{ActiveID: "wi_2", Items: []agent.WorkItem{
		{ID: "wi_1", Title: "Email Acme's billing contact", Status: agent.WorkDone, Closure: agent.ClosureConfirmed},
		{ID: "wi_2", Title: "Get a payment date", Status: agent.WorkActive},
	}}}
	if err := f.store.SaveState(f.ctx, mandateID, st); err != nil {
		t.Fatal(err)
	}
	stored, _, err := f.store.GetThread(f.ctx, Scope(f.p), threadID)
	if err != nil {
		t.Fatal(err)
	}

	// Nothing worth saying happened, but the header moved: the narrator
	// bumps the thread's version so every open stream re-reads it.
	f.appendEvents(mandateID, 1, "mandate.progress", progressEvent)
	if err := f.svc.narrate(f.due(threadID)); err != nil {
		t.Fatal(err)
	}
	after, _, err := f.store.GetThread(f.ctx, Scope(f.p), threadID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Version <= stored.Version || after.JobDigest == nil {
		t.Fatalf("version %d -> %d, digest %v; want a bump when the job changed", stored.Version, after.Version, after.JobDigest)
	}
	thread, err := f.svc.Get(f.ctx, f.p, threadID)
	if err != nil {
		t.Fatal(err)
	}
	job := thread.Job
	if job == nil || job.Done != 1 || job.Total != 2 || job.Now == nil || *job.Now != "Get a payment date" || len(job.Items) != 2 {
		t.Fatalf("job = %+v, want 1 of 2 done and what it's doing now", job)
	}

	// A second pass over a job that hasn't changed leaves the version alone.
	f.appendEvents(mandateID, 1, "mandate.progress", progressEvent)
	if err := f.svc.narrate(f.due(threadID)); err != nil {
		t.Fatal(err)
	}
	again, _, err := f.store.GetThread(f.ctx, Scope(f.p), threadID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Version != after.Version {
		t.Fatalf("version %d -> %d with no change to show", after.Version, again.Version)
	}
}
