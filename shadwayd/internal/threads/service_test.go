package threads

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func TestReplyStreamsTextAndSavesOnce(t *testing.T) {
	f := newFixture(t, textReply("Hel", "lo! ", "How can I help?"))
	reply, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Hi there", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Thread.Reply == nil || reply.Thread.Reply.State != gen.ThreadReplyStateRunning || len(reply.Thread.Messages) != 1 {
		t.Fatalf("accepted thread = %+v, want the saved message and a running reply", reply.Thread)
	}
	events := collect(t, reply)
	last := events[len(events)-1]
	if last.Type != eventDone {
		t.Fatalf("events = %v, want text then done", types(events))
	}
	text := ""
	for _, e := range events {
		if e.Type == eventText {
			text += e.Data.(textDelta).Delta
		}
	}
	if text != "Hello! How can I help?" {
		t.Fatalf("streamed text = %q", text)
	}
	done := last.Data.(replyDone).Thread
	if len(done.Messages) != 2 || done.Messages[1].Id != reply.ReplyID || done.Messages[1].Text != "Hello! How can I help?" ||
		done.Reply != nil || done.Revision != 2 {
		t.Fatalf("finished thread = %+v", done)
	}
	stored, err := f.svc.Get(f.ctx, f.p, done.Id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Revision != 2 || len(stored.Messages) != 2 || stored.Reply != nil {
		t.Fatalf("stored thread = %+v", stored)
	}
}

func TestResendReplaysAnsweredMessage(t *testing.T) {
	s := &script{steps: []planFunc{textReply("First answer.")}}
	f := newFixture(t, s.plan)
	first, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Question", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, first)
	again, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Question", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || again.ReplyID != first.ReplyID || again.Thread.Id != first.Thread.Id || len(again.Thread.Messages) != 2 {
		t.Fatalf("resend = %+v, want the first reply replayed", again)
	}
	if s.count() != 1 {
		t.Fatalf("model calls = %d, want 1", s.count())
	}
	if _, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Different", ClientMessageID: "client-msg-1"}); !errors.Is(err, ErrIdempotency) {
		t.Fatalf("reused id with new text: err = %v, want ErrIdempotency", err)
	}
}

func TestSendChecksRevision(t *testing.T) {
	f := newFixture(t, textReply("Sure."))
	first, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "One", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, first)
	if _, err := f.svc.Send(f.ctx, f.p, first.Thread.Id, SendInput{Message: "Two", ClientMessageID: "client-msg-2", ExpectedRevision: 1}); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale revision: err = %v, want ErrRevisionConflict", err)
	}
	next, err := f.svc.Send(f.ctx, f.p, first.Thread.Id, SendInput{Message: "Two", ClientMessageID: "client-msg-2", ExpectedRevision: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := collect(t, next); got[len(got)-1].Type != eventDone {
		t.Fatalf("events = %v", types(got))
	}
}

func TestRunningReplyRefusesNewMessagesAndReattachesResends(t *testing.T) {
	release := make(chan struct{})
	f := newFixture(t, func(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
		if err := streamReply(req, "Working"); err != nil {
			return modeldriver.Completion{}, err
		}
		select {
		case <-release:
		case <-ctx.Done():
			return modeldriver.Completion{}, ctx.Err()
		}
		return turnCompletion(Turn{Action: actionReply, Reply: "Working on it."}), nil
	})
	first, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Long one", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	waitFor(t, func() bool { return f.svc.hub.running(first.Thread.Id, first.ReplyID) })

	if _, err := f.svc.Send(f.ctx, f.p, first.Thread.Id, SendInput{Message: "Another", ClientMessageID: "client-msg-2", ExpectedRevision: 1}); !errors.Is(err, ErrReplyInProgress) {
		t.Fatalf("message during a reply: err = %v, want ErrReplyInProgress", err)
	}
	// A resend is how a client that lost its connection finds the reply again.
	waitFor(t, func() bool {
		r, _ := f.svc.Create(f.ctx, f.p, SendInput{Message: "Long one", ClientMessageID: "client-msg-1"})
		if r == nil {
			return false
		}
		defer r.Close()
		return len(r.CatchUp) > 0
	})
	again, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Long one", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Replayed || again.ReplyID != first.ReplyID || len(again.CatchUp) != 1 || again.CatchUp[0].Data.(textDelta).Delta != "Working" {
		t.Fatalf("reattach = %+v, want the running reply with its text so far", again)
	}
	close(release)
	if events := collect(t, again); events[len(events)-1].Type != eventDone {
		t.Fatalf("reattached events = %v", types(events))
	}
}

func TestStaleReplyRestartsOnResend(t *testing.T) {
	s := &script{steps: []planFunc{
		func(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
			return modeldriver.Completion{}, errors.New("upstream closed the connection")
		},
		textReply("Back again."),
	}}
	f := newFixture(t, s.plan)
	first, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Hello", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	failed := collect(t, first)
	if last := failed[len(failed)-1]; last.Type != eventError || last.Data.(replyError).Code != codeGenerationFailed {
		t.Fatalf("events = %v, want a generation failure", types(failed))
	}
	thread, err := f.svc.Get(f.ctx, f.p, first.Thread.Id)
	if err != nil {
		t.Fatal(err)
	}
	if thread.Reply == nil || thread.Reply.State != gen.ThreadReplyStateFailed || thread.Reply.Error == nil {
		t.Fatalf("failed reply = %+v", thread.Reply)
	}

	// Another process owns a running reply: recent means it is still live
	// there; older than any reply can run means its process is gone.
	setTurn := func(owner string, started time.Time) {
		t.Helper()
		if _, err := f.pool.Exec(f.ctx,
			`update threads set turn_owner = $2, turn_started_at = $3, turn_error = null where id = $1`,
			first.Thread.Id, owner, started); err != nil {
			t.Fatal(err)
		}
	}
	setTurn("boot_elsewhere", time.Now())
	if _, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Hello", ClientMessageID: "client-msg-1"}); !errors.Is(err, ErrReplyInProgress) {
		t.Fatalf("live reply elsewhere: err = %v, want ErrReplyInProgress", err)
	}
	setTurn("boot_elsewhere", time.Now().Add(-5*time.Minute))
	restarted, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Hello", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Replayed || restarted.ReplyID == first.ReplyID {
		t.Fatalf("stale resend = %+v, want a new reply", restarted)
	}
	events := collect(t, restarted)
	done := events[len(events)-1].Data.(replyDone).Thread
	if len(done.Messages) != 2 || done.Messages[1].Text != "Back again." || done.Reply != nil {
		t.Fatalf("restarted thread = %+v", done)
	}

	// A reply this process owns but no longer runs (its save failed, say) is
	// stale at once.
	if _, err := f.pool.Exec(f.ctx,
		`insert into thread_messages (thread_id, seq, id, role, kind, body) values ($1, 3, 'client-msg-3', 'user', 'message', 'Again')`,
		first.Thread.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx,
		`update threads set turn_id = 'msg_orphan', turn_client_id = 'client-msg-3', turn_owner = $2, turn_started_at = now(), turn_error = null where id = $1`,
		first.Thread.Id, f.svc.boot); err != nil {
		t.Fatal(err)
	}
	orphan, err := f.svc.Send(f.ctx, f.p, first.Thread.Id, SendInput{Message: "Again", ClientMessageID: "client-msg-3", ExpectedRevision: 99})
	if err != nil {
		t.Fatal(err)
	}
	if orphan.ReplyID == "msg_orphan" {
		t.Fatal("orphaned reply was reattached instead of restarted")
	}
	if events := collect(t, orphan); events[len(events)-1].Type != eventDone {
		t.Fatalf("orphan restart events = %v", types(events))
	}
}

func TestMalformedReplyIsRetriedWithReset(t *testing.T) {
	s := &script{steps: []planFunc{
		func(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
			if err := streamReply(req, "Half a thou"); err != nil {
				return modeldriver.Completion{}, err
			}
			time.Sleep(3 * textFlushInterval) // let the half reply reach readers
			return modeldriver.Completion{StopReason: modeldriver.StopToolUse,
				ToolCalls: []modeldriver.ToolCall{{Name: respondToolName, Input: []byte(`{"action":`)}}}, nil
		},
		textReply("A whole thought."),
	}}
	f := newFixture(t, s.plan)
	reply, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Think", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	events := collect(t, reply)
	if got := types(events); !slices.Equal(got, []string{eventText, eventReset, eventText, eventDone}) {
		t.Fatalf("events = %v, want text, reset, text, done", got)
	}
	if done := events[3].Data.(replyDone).Thread; done.Messages[1].Text != "A whole thought." {
		t.Fatalf("saved reply = %q", done.Messages[1].Text)
	}
}

func TestRetryTellsTheModelWhatWasRejected(t *testing.T) {
	var second string
	s := &script{steps: []planFunc{
		func(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
			job := JobSpec{Title: "Opening hours", Objective: "Find the hours", Steps: []string{"Open the museum's site"},
				Capabilities: []string{"browser"}, DoneWhen: "Hours found"}
			return turnCompletion(Turn{Action: actionStart, Reply: "Here's the plan.", Job: &job}), nil
		},
		func(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
			second = req.System
			return textReply("Which museum?")(ctx, req)
		},
	}}
	f := newFixture(t, s.plan)
	reply, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Find the hours", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, reply)
	if !strings.Contains(second, "rejected") || !strings.Contains(second, "availableCapabilities") {
		t.Fatalf("retry did not say what to fix; system prompt ends %q", second[max(0, len(second)-300):])
	}
}

func TestStopInterruptsRunningReplies(t *testing.T) {
	f := newFixture(t, func(ctx context.Context, _ modeldriver.Request) (modeldriver.Completion, error) {
		<-ctx.Done()
		return modeldriver.Completion{}, ctx.Err()
	})
	reply, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Take your time", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go f.svc.Stop(ctx)
	events := collect(t, reply)
	if last := events[len(events)-1]; last.Type != eventError || last.Data.(replyError).Code != codeInterrupted {
		t.Fatalf("events = %v, want interrupted", types(events))
	}
	waitFor(t, func() bool {
		thread, _, err := f.store.GetThread(f.ctx, Scope(f.p), reply.Thread.Id)
		return err == nil && thread.TurnError != nil && *thread.TurnError == codeInterrupted && thread.TurnOwner == nil
	})
	if _, err := f.svc.Send(f.ctx, f.p, reply.Thread.Id, SendInput{Message: "x", ClientMessageID: "client-msg-2", ExpectedRevision: 1}); !errors.As(err, new(*BusyError)) {
		t.Fatalf("send after stop: err = %v, want BusyError", err)
	}
}

func TestThreadsArePrivateToTheirOwner(t *testing.T) {
	f := newFixture(t, textReply("Hi."))
	reply, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Mine", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, reply)
	other := f.p
	other.ActorID = "act_01K2GY1A2B3C4D5E6F7GHJKMNP"
	if _, err := f.svc.Get(f.ctx, other, reply.Thread.Id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("another person's read: err = %v, want not found", err)
	}
	list, err := f.svc.List(f.ctx, f.p, 10, "")
	if err != nil || len(list.Data) != 1 || list.Data[0].Id != reply.Thread.Id {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
