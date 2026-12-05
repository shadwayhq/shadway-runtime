package agent_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/scheduler"
)

// recordingAsker records each ask and answers with an id derived from its key,
// as the hosted asker does: the same key is the same decision.
type recordingAsker struct {
	mu      sync.Mutex
	reqs    []agent.AskRequest
	refuse  string
	byKey   map[string]string
	nextNum int
}

func (a *recordingAsker) Ask(_ context.Context, req agent.AskRequest) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refuse != "" {
		return "", &agent.AskRefusedError{Reason: a.refuse}
	}
	if a.byKey == nil {
		a.byKey = map[string]string{}
	}
	if id, ok := a.byKey[req.Key]; ok {
		return id, nil
	}
	a.reqs = append(a.reqs, req)
	a.nextNum++
	id := "apr_" + strings.Repeat("A", a.nextNum)
	a.byKey[req.Key] = id
	return id, nil
}

func (a *recordingAsker) asked() []agent.AskRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.AskRequest(nil), a.reqs...)
}

func bookingAsk() shadway.Ask {
	return shadway.Ask{
		Headline: "Priya can only do Oct 20. Book it?",
		Choices: []shadway.AskChoice{
			{Label: "Offer a remote interview Thursday", Suggested: true},
			{Label: "Book Oct 20"},
		},
	}
}

func answerSignal(decisionID, kind string) agent.Signal {
	return agent.EventSignal(shadway.ExternalEvent{
		Provider: "decision", ProviderEventID: decisionID, Capability: "decision", Kind: kind,
		CorrelationKey: "decision:" + decisionID,
		Payload:        map[string]any{"decision": decisionID, "choice_id": "1", "choice": "Offer a remote interview Thursday"},
	})
}

// TestAskOpensAWaitOnlyItsAnswerCloses proves a plan's question is recorded
// once, opens a decision wait, and the job resumes only when that decision is
// answered: another decision's answer leaves it open.
func TestAskOpensAWaitOnlyItsAnswerCloses(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{Asks: []shadway.Ask{bookingAsk()}, Next: agent.Directive{Kind: agent.DirectiveAwait, Timeout: time.Minute}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "booked"}},
	}
	asker := &recordingAsker{}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Asker = asker
		d.ContinuationDeriver = fakeDeriver{}
	})
	handle := h.start(t, "task-1")

	waitFor(t, func() bool { return len(asker.asked()) == 1 })
	req := asker.asked()[0]
	if req.Ask.Choices[0].ID != "1" || req.ExpiresAt.Sub(req.RequestedAt) != agent.DefaultDecisionWait {
		t.Fatalf("request = %+v", req)
	}
	waitFor(t, func() bool { return hasLoopNote(h, "decision_asked") })

	// Another question's answer does not close this one.
	if err := scheduler.Wake(h.rt, "task-1", agent.AwaitTopic("task-1"), answerSignal("apr_other", agent.DecisionAnswered), "other"); err != nil {
		t.Fatal(err)
	}
	// The job wakes on it (it is an event), sees nothing changed, and plans
	// done. The decision wait must still be open.
	out, err := handle.GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("outcome = %+v", out)
	}
	st := h.store.snapshot()
	if len(st.Continuations) != 1 || st.Continuations[0].Status != agent.ContinuationOpen {
		t.Fatalf("continuations = %+v, want the decision still open", st.Continuations)
	}
	if st.Continuations[0].Subject != bookingAsk().Headline || st.Continuations[0].DecisionID != "apr_A" {
		t.Fatalf("continuation = %+v", st.Continuations[0])
	}
}

// TestAskAnswerSatisfiesItsWait proves the matching answer closes the wait.
func TestAskAnswerSatisfiesItsWait(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{Asks: []shadway.Ask{bookingAsk()}, Next: agent.Directive{Kind: agent.DirectiveAwait, Timeout: time.Minute}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "booked"}},
	}
	asker := &recordingAsker{}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.Asker = asker
		d.ContinuationDeriver = fakeDeriver{}
	})
	handle := h.start(t, "task-1")
	// The await topic buffers a signal sent before the job parks, so the
	// answer only has to follow the ask.
	waitFor(t, func() bool { return hasLoopNote(h, "decision_asked") })
	if err := scheduler.Wake(h.rt, "task-1", agent.AwaitTopic("task-1"), answerSignal("apr_A", agent.DecisionAnswered), "decision:apr_A"); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.GetResult(); err != nil {
		t.Fatal(err)
	}
	c := h.store.snapshot().Continuations[0]
	if c.Status != agent.ContinuationSatisfied || c.SatisfiedBy != "apr_A" {
		t.Fatalf("continuation = %+v, want satisfied by its answer", c)
	}
}

// TestAskIsNotRepeatedAndRefusalsReachThePlanner proves a question already
// open is not asked again, and a refused one becomes a note, not a failure.
func TestAskIsNotRepeatedAndRefusalsReachThePlanner(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{
		{Asks: []shadway.Ask{bookingAsk()}},
		{Asks: []shadway.Ask{bookingAsk()}},
		{Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "done"}},
	}
	asker := &recordingAsker{}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) { d.Asker = asker })
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatal(err)
	}
	if n := len(asker.asked()); n != 1 {
		t.Fatalf("asked %d times, want once", n)
	}
	if !hasLoopNote(h, "decision_duplicate") {
		t.Fatal("want a decision_duplicate note for the repeat")
	}

	refusing := &recordingAsker{refuse: "the job already has 3 open questions"}
	h2 := newHarnessWith(t, cancelTask(), plans[:1], fixedClock{ref}, agent.Config{}, func(d *agent.Deps) { d.Asker = refusing })
	out, err := h2.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("a refusal failed the run: %+v", out)
	}
	if !hasLoopNote(h2, "decision_refused") || len(h2.store.snapshot().Continuations) != 0 {
		t.Fatal("want a decision_refused note and no wait")
	}
}

func hasLoopNote(h *harness, code string) bool {
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventLoopNote && ev.Loop != nil && ev.Loop.Code == code {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}
