package threads

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/actionsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelpolicy"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// flakyMandates fails CreateMandate with the queued errors, one per call, then
// passes through, standing in for a process that dies or is refused between
// creating the agent and creating the mandate.
type flakyMandates struct {
	MandateService

	mu       sync.Mutex
	failures []error
}

func (m *flakyMandates) CreateMandate(ctx context.Context, orgID, mode, actorID string, n service.NewMandate) (storage.Mandate, error) {
	m.mu.Lock()
	if len(m.failures) > 0 {
		err := m.failures[0]
		m.failures = m.failures[1:]
		m.mu.Unlock()
		return storage.Mandate{}, err
	}
	m.mu.Unlock()
	return m.MandateService.CreateMandate(ctx, orgID, mode, actorID, n)
}

// send posts a message and returns the thread its reply finished with.
func (f *fixture) send(threadID, clientID, message string, revision int) (gen.Thread, []Event) {
	f.t.Helper()
	var (
		reply *Reply
		err   error
	)
	if threadID == "" {
		reply, err = f.svc.Create(f.ctx, f.p, SendInput{Message: message, ClientMessageID: clientID})
	} else {
		reply, err = f.svc.Send(f.ctx, f.p, threadID, SendInput{Message: message, ClientMessageID: clientID, ExpectedRevision: revision})
	}
	if err != nil {
		f.t.Fatal(err)
	}
	events := collect(f.t, reply)
	last := events[len(events)-1]
	switch data := last.Data.(type) {
	case replyDone:
		return data.Thread, events
	case replyError:
		if data.Thread != nil {
			return *data.Thread, events
		}
	}
	thread, err := f.svc.Get(f.ctx, f.p, reply.Thread.Id)
	if err != nil {
		f.t.Fatal(err)
	}
	return thread, events
}

func TestAMessageAskingForWorkStartsTheJob(t *testing.T) {
	f := newFixture(t, starting)
	thread, events := f.send("", "client-msg-1", "Get Acme to pay", 0)
	if events[len(events)-1].Type != eventDone {
		t.Fatalf("events = %v, want done", types(events))
	}
	if thread.State != gen.ThreadStateLive || thread.Mandate == nil || thread.Title != "Chase the invoice" {
		t.Fatalf("thread = state %s, mandate %v, title %q; want live on the new job", thread.State, thread.Mandate, thread.Title)
	}
	reply := thread.Messages[len(thread.Messages)-1].Text
	for _, want := range []string{"Here's the plan.", "- Email Acme's billing contact", "Done when: Acme confirms a payment date."} {
		if !strings.Contains(reply, want) {
			t.Fatalf("reply %q lacks %q", reply, want)
		}
	}
	m, err := f.mandates.Mandate(f.ctx, f.p.OrgID, f.p.Mode, *thread.Mandate)
	if err != nil {
		t.Fatal(err)
	}
	if m.Objective != "Collect the overdue invoice from Acme." || !slices.ContainsFunc(m.Guidance, func(g string) bool {
		return strings.HasPrefix(g, "The plan the person saw: Email Acme's billing contact;")
	}) {
		t.Fatalf("mandate = %q %v; want the job's objective and the plan the person saw", m.Objective, m.Guidance)
	}
}

func TestAStartCutOffMidwayFinishesWithoutASecondJob(t *testing.T) {
	flaky := &flakyMandates{failures: []error{errors.New("connection reset")}}
	f := newFixture(t, starting, func(d *Deps) {
		flaky.MandateService = d.Mandates
		d.Mandates = flaky
	})
	failed, events := f.send("", "client-msg-1", "Get Acme to pay", 0)
	if events[len(events)-1].Type != eventError || failed.State != gen.ThreadStateLaunching {
		t.Fatalf("first attempt = %v, state %s; want a failed reply with the start reserved", types(events), failed.State)
	}
	// The person resends; the agent the first attempt created is reused.
	thread, _ := f.send(failed.Id, "client-msg-1", "Get Acme to pay", failed.Revision)
	if thread.State != gen.ThreadStateLive || thread.Mandate == nil {
		t.Fatalf("resend = state %s, want live", thread.State)
	}
	if n := f.count(`select count(*) from agents where org_id = $1`, f.p.OrgID); n != 1 {
		t.Fatalf("agents = %d, want 1", n)
	}
	if n := f.count(`select count(*) from mandates where org_id = $1`, f.p.OrgID); n != 1 {
		t.Fatalf("mandates = %d, want 1", n)
	}
}

func TestANewMessageFinishesAStartLeftBehind(t *testing.T) {
	flaky := &flakyMandates{failures: []error{errors.New("connection reset")}}
	f := newFixture(t, starting, func(d *Deps) {
		flaky.MandateService = d.Mandates
		d.Mandates = flaky
	})
	failed, _ := f.send("", "client-msg-1", "Get Acme to pay", 0)
	thread, _ := f.send(failed.Id, "client-msg-2", "How's it going?", failed.Revision)
	if thread.State != gen.ThreadStateLive || len(thread.Mandates) != 1 {
		t.Fatalf("thread = state %s, mandates %v; want live on the reserved job", thread.State, thread.Mandates)
	}
	if got := thread.Messages[len(thread.Messages)-1].Text; got != "It's still running." {
		t.Fatalf("reply = %q, want the answer about the running job", got)
	}
}

func TestARefusedStartSaysWhyAndStaysAConversation(t *testing.T) {
	f := newFixture(t, starting, func(d *Deps) { d.ExecutionModel = "" })
	thread, _ := f.send("", "client-msg-1", "Get Acme to pay", 0)
	if thread.State != gen.ThreadStateDrafting || thread.Mandate != nil {
		t.Fatalf("thread = state %s, mandate %v; want a plain conversation", thread.State, thread.Mandate)
	}
	if got := thread.Messages[len(thread.Messages)-1].Text; !strings.HasPrefix(got, "I couldn't start this job") {
		t.Fatalf("reply = %q, want why it didn't start", got)
	}
	stored, _, err := f.store.GetThread(f.ctx, Scope(f.p), thread.Id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Launch != nil || stored.Draft != nil {
		t.Fatal("a refused start left its reservation behind")
	}
}

func TestStopPausesTheJobAtOnce(t *testing.T) {
	s := &script{steps: []planFunc{
		starting,
		func(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
			return turnCompletion(Turn{Action: actionSteer, Reply: "Paused. Say keep going when you want me to continue.", Changes: []ChangeSpec{{Kind: changePause}}}), nil
		},
	}}
	f := newFixture(t, s.plan)
	threadID, mandateID := f.liveThread()
	// A job can be paused once its run is live; the test's starter never
	// moves it there on its own.
	if _, err := f.pool.Exec(f.ctx, `update mandates set status = 'working' where id = $1`, mandateID); err != nil {
		t.Fatal(err)
	}
	thread, err := f.svc.Get(f.ctx, f.p, threadID)
	if err != nil {
		t.Fatal(err)
	}
	thread, _ = f.send(threadID, "client-msg-2", "Stop", thread.Revision)
	m, err := f.mandates.Mandate(f.ctx, f.p.OrgID, f.p.Mode, mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != string(gen.MandateStatusPaused) && m.PauseKind == nil {
		t.Fatalf("mandate status = %s, want paused or pausing", m.Status)
	}
	if got := thread.Messages[len(thread.Messages)-1].Text; !strings.HasPrefix(got, "Paused.") {
		t.Fatalf("reply = %q, want the confirmation", got)
	}
}

func TestStopRightAfterStartWaitsForTheRun(t *testing.T) {
	s := &script{steps: []planFunc{
		starting,
		func(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
			return turnCompletion(Turn{Action: actionSteer, Reply: "Paused.", Changes: []ChangeSpec{{Kind: changePause}}}), nil
		},
	}}
	f := newFixture(t, s.plan)
	threadID, mandateID := f.liveThread()
	thread, err := f.svc.Get(f.ctx, f.p, threadID)
	if err != nil {
		t.Fatal(err)
	}
	// The run goes live a moment after the person says stop.
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = f.pool.Exec(f.ctx, `update mandates set status = 'working' where id = $1`, mandateID)
	}()
	thread, _ = f.send(threadID, "client-msg-2", "Stop", thread.Revision)
	if got := thread.Messages[len(thread.Messages)-1].Text; got != "Paused." {
		t.Fatalf("reply = %q, want the pause confirmed", got)
	}
	m, err := f.mandates.Mandate(f.ctx, f.p.OrgID, f.p.Mode, mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != string(gen.MandateStatusPaused) && m.PauseKind == nil {
		t.Fatalf("mandate status = %s, want paused or pausing", m.Status)
	}
}

func TestNewInstructionsAddToTheJobsGuidance(t *testing.T) {
	s := &script{steps: []planFunc{
		starting,
		func(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
			return turnCompletion(Turn{Action: actionSteer, Reply: "Got it, email only.", Changes: []ChangeSpec{{Kind: changeGuidance, Guidance: []string{"Use email only. Never call."}}}}), nil
		},
	}}
	f := newFixture(t, s.plan)
	threadID, mandateID := f.liveThread()
	thread, err := f.svc.Get(f.ctx, f.p, threadID)
	if err != nil {
		t.Fatal(err)
	}
	f.send(threadID, "client-msg-2", "Actually, only email", thread.Revision)
	m, err := f.mandates.Mandate(f.ctx, f.p.OrgID, f.p.Mode, mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(m.Guidance, "Stay polite.") || !slices.Contains(m.Guidance, "Use email only. Never call.") {
		t.Fatalf("guidance = %v, want the old guidance kept and the new added", m.Guidance)
	}
}

func TestAPromiseWithoutWorkIsSentBackToStartTheJob(t *testing.T) {
	var corrected string
	s := &script{steps: []planFunc{
		textReply("I'll send each of them a follow-up and report back."),
		func(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
			corrected = req.System
			return starting(ctx, req)
		},
	}}
	f := newFixture(t, s.plan)
	thread, _ := f.send("", "client-msg-1", "Follow up with everyone who hasn't replied", 0)
	if thread.State != gen.ThreadStateLive {
		t.Fatalf("state = %s, want the job started on the retry", thread.State)
	}
	if !strings.Contains(corrected, "promises work") {
		t.Fatalf("retry did not say what was wrong; prompt ends %q", corrected[max(0, len(corrected)-300):])
	}
}

func TestFollowUpAfterFinishedJobStartsAnother(t *testing.T) {
	var (
		mu     sync.Mutex
		system string
	)
	f := newFixture(t, func(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
		mu.Lock()
		system = req.System
		mu.Unlock()
		return starting(ctx, req)
	})
	threadID, first := f.liveThread()
	if _, err := f.pool.Exec(f.ctx, `update mandates set status = 'completed', current_summary = 'Acme will pay on Friday.' where id = $1`, first); err != nil {
		t.Fatal(err)
	}
	thread, err := f.svc.Get(f.ctx, f.p, threadID)
	if err != nil {
		t.Fatal(err)
	}
	thread, _ = f.send(threadID, "client-msg-2", "Now chase Globex too", thread.Revision)
	mu.Lock()
	prompt := system
	mu.Unlock()
	if !strings.Contains(prompt, "Acme will pay on Friday.") || !strings.Contains(prompt, `"state":"job_finished"`) {
		t.Fatalf("follow-up prompt lacks the previous result:\n%s", prompt)
	}
	if len(thread.Mandates) != 2 || *thread.Mandate == first || thread.Mandates[1] != *thread.Mandate {
		t.Fatalf("follow-up mandates = %v, current %v", thread.Mandates, *thread.Mandate)
	}
	stored, _, err := f.store.GetThread(f.ctx, Scope(f.p), threadID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.NarratedSeq != 0 || stored.WatchMandateID == nil || *stored.WatchMandateID != *thread.Mandate {
		t.Fatalf("narration follows %v from %d, want the new job from 0", stored.WatchMandateID, stored.NarratedSeq)
	}
}

func TestTheJobGetsTheDateThePersonGave(t *testing.T) {
	f := newFixture(t, func(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
		job := invoiceJob()
		job.Due = "2026-10-17"
		return turnCompletion(Turn{Action: actionStart, Reply: "Here's the plan.", Job: &job}), nil
	})
	_, mandateID := f.liveThread()
	m, err := f.mandates.Mandate(f.ctx, f.p.OrgID, f.p.Mode, mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if m.Deadline == nil || !m.Deadline.Equal(time.Date(2026, 10, 17, 23, 59, 59, 0, time.UTC)) {
		t.Fatalf("deadline = %v, want the end of Oct 17", m.Deadline)
	}
}

func TestReachOnlyNarrowsWhatIsConnected(t *testing.T) {
	draft := Draft{Apps: []string{"google_drive", "microsoft_outlook", "google_drive"}, Effects: []string{"create", "share_everything", "read"}}
	r := reachFor(draft, []string{"google_drive", "google_sheets"})
	if r == nil || !slices.Equal(r.Apps, []string{"google_drive"}) ||
		!slices.Equal(r.Effects, []gen.RecipeEffectType{gen.RecipeEffectTypeCreate, gen.RecipeEffectTypeRead}) {
		t.Fatalf("reach = %+v; want only the connected app it asked for and real kinds of change", r)
	}
	if reachFor(Draft{Apps: []string{"microsoft_outlook"}, Effects: []string{"send"}}, []string{"google_drive"}) != nil {
		t.Fatal("a job whose apps are all disconnected reached something")
	}
	if reachFor(Draft{Effects: []string{"send"}}, []string{"google_drive"}) != nil {
		t.Fatal("a job that asked for no apps reached the workspace's")
	}
}

func TestAppsConnectedSinceJoinTheJobsReach(t *testing.T) {
	draft := Draft{Apps: []string{"google_drive"}, Connect: []string{"google_sheets", "microsoft_outlook"}, Effects: []string{"create"}}
	r := reachFor(draft, []string{"google_drive", "google_sheets"})
	if r == nil || !slices.Equal(r.Apps, []string{"google_drive", "google_sheets"}) {
		t.Fatalf("reach = %+v; want the connected app and the one connected since, not the one still unconnected", r)
	}
}

func TestDueDateIsTheEndOfTheDayGiven(t *testing.T) {
	picked := time.Date(2026, 10, 20, 22, 59, 59, 0, time.FixedZone("BST", 3600))
	if got := dueBy(&picked, "2026-10-17"); got == nil || !got.Equal(picked) {
		t.Fatalf("deadline = %v, want the one picked", got)
	}
	if got := dueBy(nil, "2026-10-17"); got == nil || !got.Equal(time.Date(2026, 10, 17, 23, 59, 59, 0, time.UTC)) {
		t.Fatalf("deadline = %v, want the end of the day", got)
	}
	if got := dueBy(nil, ""); got != nil {
		t.Fatalf("deadline = %v, want none", got)
	}
}

// startArguments is a start's respond call split where a provider's stream
// finishes the job: head ends with the job's closing brace, tail is the rest.
func startArguments(job JobSpec) (head, tail string) {
	raw, _ := json.Marshal(job)
	return `{"action":"start","reply":"Here's the plan.","job":` + string(raw), `}`
}

// streamArguments calls the request's argument hook with every few bytes more
// of raw, the way a provider streams a tool call.
func streamArguments(req modeldriver.Request, raw string) error {
	for end := 16; ; end += 16 {
		end = min(end, len(raw))
		if err := req.OnToolArguments(0, raw[:end]); err != nil {
			return err
		}
		if end == len(raw) {
			return nil
		}
	}
}

func TestAStartLaunchesBeforeItsReplyEnds(t *testing.T) {
	var (
		f        *fixture
		launched atomic.Bool
	)
	f = newFixture(t, func(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
		head, tail := startArguments(invoiceJob())
		if err := streamArguments(req, head); err != nil {
			return modeldriver.Completion{}, err
		}
		// The rest of the call is slow to come; the job is created meanwhile.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			var n int
			if f.pool.QueryRow(ctx, `select count(*) from mandates where org_id = $1`, f.p.OrgID).Scan(&n) == nil && n == 1 {
				launched.Store(true)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := streamArguments(req, head+tail); err != nil {
			return modeldriver.Completion{}, err
		}
		return turnCompletion(Turn{Action: actionStart, Reply: "Here's the plan.", Job: ptr(invoiceJob())}), nil
	})
	thread, _ := f.send("", "client-msg-1", "Get Acme to pay", 0)
	if !launched.Load() {
		t.Fatal("the job was not created until the model's call ended")
	}
	if thread.State != gen.ThreadStateLive || thread.Mandate == nil {
		t.Fatalf("thread = state %s, want live on the new job", thread.State)
	}
	if n := f.count(`select count(*) from mandates where org_id = $1`, f.p.OrgID); n != 1 {
		t.Fatalf("mandates = %d, want 1", n)
	}
}

func TestALaunchedJobStandsWhenTheRestOfItsReplyBreaks(t *testing.T) {
	s := &script{steps: []planFunc{
		func(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
			head, _ := startArguments(invoiceJob())
			if err := streamArguments(req, head); err != nil {
				return modeldriver.Completion{}, err
			}
			return modeldriver.Completion{}, modeldriver.NewError("test", modeldriver.ClassMalformedResponse, 0, "", "stream cut off", nil)
		},
		starting,
	}}
	f := newFixture(t, s.plan)
	thread, events := f.send("", "client-msg-1", "Get Acme to pay", 0)
	if events[len(events)-1].Type != eventDone || thread.State != gen.ThreadStateLive {
		t.Fatalf("events = %v, state %s; want the launched job live", types(events), thread.State)
	}
	if s.count() != 1 {
		t.Fatalf("model calls = %d, want 1: a launched job is not generated again", s.count())
	}
	if n := f.count(`select count(*) from mandates where org_id = $1`, f.p.OrgID); n != 1 {
		t.Fatalf("mandates = %d, want 1", n)
	}
	if got := thread.Messages[len(thread.Messages)-1].Text; !strings.HasPrefix(got, "Here's the plan.\n\n- Email Acme's billing contact") {
		t.Fatalf("reply = %q, want the streamed sentence over the launched plan", got)
	}
}

func TestAnInvalidJobLaunchesNothingUntilARetryFixesIt(t *testing.T) {
	invalid := invoiceJob()
	invalid.Capabilities = []string{"browser"}
	streamed := func(job JobSpec) planFunc {
		return func(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
			head, tail := startArguments(job)
			if err := streamArguments(req, head+tail); err != nil {
				return modeldriver.Completion{}, err
			}
			return turnCompletion(Turn{Action: actionStart, Reply: "Here's the plan.", Job: &job}), nil
		}
	}
	s := &script{steps: []planFunc{streamed(invalid), streamed(invoiceJob())}}
	f := newFixture(t, s.plan)
	thread, _ := f.send("", "client-msg-1", "Get Acme to pay", 0)
	if s.count() != 2 || thread.State != gen.ThreadStateLive {
		t.Fatalf("model calls = %d, state %s; want the retry's job live", s.count(), thread.State)
	}
	if n := f.count(`select count(*) from mandates where org_id = $1`, f.p.OrgID); n != 1 {
		t.Fatalf("mandates = %d, want 1", n)
	}
	if n := f.count(`select count(*) from agents where org_id = $1`, f.p.OrgID); n != 1 {
		t.Fatalf("agents = %d, want 1", n)
	}
}

// The finished call can disagree with what streamed only through a provider
// fault, but whatever it says, the job that launched is the job the person is
// shown.
func TestTheLaunchedJobIsTheOneThePlanShows(t *testing.T) {
	other := JobSpec{Title: "Chase Globex", Objective: "Collect Globex's invoice.", Steps: []string{"Email Globex"}, DoneWhen: "Globex pays."}
	cases := []struct {
		name      string
		final     Turn
		wantReply string
	}{
		{name: "no job", final: Turn{Action: actionReply, Reply: "Sure."}, wantReply: "Here's the plan."},
		{name: "another job", final: Turn{Action: actionStart, Reply: "On it.", Job: &other}, wantReply: "On it."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, func(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
				head, tail := startArguments(invoiceJob())
				if err := streamArguments(req, head+tail); err != nil {
					return modeldriver.Completion{}, err
				}
				return turnCompletion(tc.final), nil
			})
			thread, _ := f.send("", "client-msg-1", "Get Acme to pay", 0)
			if thread.State != gen.ThreadStateLive || thread.Title != "Chase the invoice" {
				t.Fatalf("thread = state %s, title %q; want live on the launched job", thread.State, thread.Title)
			}
			m, err := f.mandates.Mandate(f.ctx, f.p.OrgID, f.p.Mode, *thread.Mandate)
			if err != nil {
				t.Fatal(err)
			}
			if m.Objective != invoiceJob().Objective {
				t.Fatalf("objective = %q, want the launched job's", m.Objective)
			}
			want := tc.wantReply + "\n\n- Email Acme's billing contact"
			if got := thread.Messages[len(thread.Messages)-1].Text; !strings.HasPrefix(got, want) {
				t.Fatalf("reply = %q, want it to start %q", got, want)
			}
			if n := f.count(`select count(*) from mandates where org_id = $1`, f.p.OrgID); n != 1 {
				t.Fatalf("mandates = %d, want 1", n)
			}
		})
	}
}

// meetingActions registers the actions capabilities, but only together with a
// policy read: each waits for the other, so in series both give up.
type meetingActions struct {
	store *storage.Store
	meet  chan struct{}
}

func (a meetingActions) Ensure(ctx context.Context, orgID, mode string) error {
	select {
	case a.meet <- struct{}{}:
	case <-time.After(2 * time.Second):
		return errors.New("registered actions alone")
	}
	return service.SyncManagedCapabilities(ctx, a.store, orgID, mode, []service.ManagedCapabilitySpec{
		{Vocabulary: actionsbind.Vocabulary, Activate: append(slices.Clone(actionsbind.Granted), actionsbind.Always...)},
	})
}

type meetingPolicy struct{ meet chan struct{} }

func (p meetingPolicy) Policy(context.Context, string) (modelpolicy.Policy, error) {
	select {
	case <-p.meet:
		return modelpolicy.Policy{}, nil
	case <-time.After(2 * time.Second):
		return modelpolicy.Policy{}, errors.New("read the policy alone")
	}
}

func TestALaunchReadsAndRegistersAtOnce(t *testing.T) {
	meet := make(chan struct{})
	f := newFixture(t, starting, func(d *Deps) {
		d.Actions = meetingActions{store: d.Store, meet: meet}
		d.ModelPolicy = meetingPolicy{meet: meet}
	})
	thread, events := f.send("", "client-msg-1", "Get Acme to pay", 0)
	if thread.State != gen.ThreadStateLive {
		t.Fatalf("events = %v, state %s; want live", types(events), thread.State)
	}
	if n := f.count(`select count(*) from audit_events where org_id = $1 and action in ('agent.created', 'mandate.created')`, f.p.OrgID); n != 2 {
		t.Fatalf("audit rows = %d, want one per created agent and mandate", n)
	}
}
