package inbound

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeReopener struct {
	taskID string
	err    error
	got    []service.ReopenRequest
}

func (f *fakeReopener) ReopenMandate(_ context.Context, r service.ReopenRequest) (string, error) {
	f.got = append(f.got, r)
	return f.taskID, f.err
}

type fakeRecorder struct{ events []shadway.ExternalEvent }

func (f *fakeRecorder) Record(_ context.Context, ev shadway.ExternalEvent) error {
	f.events = append(f.events, ev)
	return nil
}

type runLookup map[string]string

func (r runLookup) LatestMandateRun(_ context.Context, id string) (storage.MandateRun, error) {
	return storage.MandateRun{TaskID: r[id]}, nil
}

func reopenStep(jobs *fakeReopener, rec *fakeRecorder) *ReopenStep {
	return &ReopenStep{Jobs: jobs, Recorder: rec, Store: runLookup{"mnd_done": "mnd_done/r1"},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func reopenMessage(jobs ...storage.ConversationJob) Message {
	msg := inboundMessage("Is Tuesday still ok?", "")
	msg.LeaseToken = "rtl_1"
	return Message{
		Conversation: storage.Conversation{ID: "cnv_1", OrgID: "org_1", Mode: "test", ContactAddress: "+14155552671"},
		Message:      msg, Jobs: jobs,
	}
}

func TestReopenCandidate(t *testing.T) {
	recent := now.Add(-24 * time.Hour)
	cases := map[string]struct {
		jobs   []storage.ConversationJob
		wantID string
	}{
		"completed within window": {jobs: []storage.ConversationJob{{MandateID: "a", Status: "completed", LastActiveAt: recent}}, wantID: "a"},
		"expired reopens":         {jobs: []storage.ConversationJob{{MandateID: "a", Status: "expired", LastActiveAt: recent}}, wantID: "a"},
		"canceled is skipped": {jobs: []storage.ConversationJob{
			{MandateID: "a", Status: "canceled", LastActiveAt: recent},
			{MandateID: "b", Status: "failed", LastActiveAt: recent.Add(-time.Hour)},
		}, wantID: "b"},
		"too old":       {jobs: []storage.ConversationJob{{MandateID: "a", Status: "completed", LastActiveAt: now.Add(-31 * 24 * time.Hour)}}},
		"only canceled": {jobs: []storage.ConversationJob{{MandateID: "a", Status: "canceled", LastActiveAt: recent}}},
		"no jobs":       {},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, ok := reopenCandidate(tc.jobs, now)
			if ok != (tc.wantID != "") || got.MandateID != tc.wantID {
				t.Errorf("candidate = %q (ok=%v), want %q", got.MandateID, ok, tc.wantID)
			}
		})
	}
}

func TestReopenRecordsThenReopensOnTheText(t *testing.T) {
	jobs := &fakeReopener{taskID: "mnd_done/r2"}
	rec := &fakeRecorder{}
	out, handled, err := reopenStep(jobs, rec).Handle(context.Background(),
		reopenMessage(storage.ConversationJob{MandateID: "mnd_done", Status: "completed", LastActiveAt: now.Add(-time.Hour)}))
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if !out.Settled || out.MandateID != "mnd_done" || out.Disposition != DispositionReopened {
		t.Errorf("outcome = %+v", out)
	}
	if len(rec.events) != 1 || rec.events[0].TaskID != "mnd_done/r1" || rec.events[0].Payload["body"] != "Is Tuesday still ok?" {
		t.Errorf("recorded = %+v, want the text on the finished run's stream", rec.events)
	}
	r := jobs.got[0]
	if r.Message.LeaseToken != "rtl_1" || r.Message.ID != "cmsg_1" || r.Wake.Data["kind"] != KindReceived {
		t.Errorf("reopen request = %+v", r)
	}
}

func TestReopenDeclinedPassesTheTextOn(t *testing.T) {
	jobs := &fakeReopener{err: &storage.PlanLimitError{Reason: "open_mandates"}}
	_, handled, err := reopenStep(jobs, &fakeRecorder{}).Handle(context.Background(),
		reopenMessage(storage.ConversationJob{MandateID: "mnd_done", Status: "completed", LastActiveAt: now}))
	if err != nil || handled {
		t.Errorf("handled=%v err=%v, want the next step to take it", handled, err)
	}
}

func TestReopenLostRetries(t *testing.T) {
	jobs := &fakeReopener{err: storage.ErrReopenLost}
	_, _, err := reopenStep(jobs, &fakeRecorder{}).Handle(context.Background(),
		reopenMessage(storage.ConversationJob{MandateID: "mnd_done", Status: "completed", LastActiveAt: now}))
	if !errors.Is(err, storage.ErrReopenLost) {
		t.Errorf("err = %v, want a retry", err)
	}
}

func TestReopenStartFailureStillSettles(t *testing.T) {
	jobs := &fakeReopener{taskID: "mnd_done/r2", err: errors.New("scheduler down")}
	out, handled, err := reopenStep(jobs, &fakeRecorder{}).Handle(context.Background(),
		reopenMessage(storage.ConversationJob{MandateID: "mnd_done", Status: "completed", LastActiveAt: now}))
	if err != nil || !handled || !out.Settled {
		t.Errorf("out=%+v handled=%v err=%v; a committed reopen is settled even if its start failed", out, handled, err)
	}
}
