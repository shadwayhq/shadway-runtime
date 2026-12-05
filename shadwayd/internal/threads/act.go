package threads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ruleproposals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulewriter"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
)

// turnResult is what a carried-out turn saves with its reply.
type turnResult struct {
	// body is the reply as the person reads it.
	body string
	// started is the job a start created; the thread goes live on it.
	started *launch
	// title names the thread after the job it started.
	title string
	// abandoned clears a start reservation the runtime refused, so the thread
	// is a plain conversation again.
	abandoned bool
}

// apply folds the result into the thread inside the reply's write.
func (r turnResult) apply(t *storage.Thread) {
	switch {
	case r.started != nil:
		mandateID := r.started.MandateID
		t.State = "live"
		t.Title = r.title
		t.MandateID = &mandateID
		if !slices.Contains(t.MandateIDs, mandateID) {
			t.MandateIDs = append(slices.Clone(t.MandateIDs), mandateID)
		}
		// A follow-up job's event sequence starts over, so narration does too.
		t.WatchMandateID = &mandateID
		t.NarratedSeq, t.Narrations, t.NarrationClaimedUntil = 0, 0, nil
	case r.abandoned:
		t.State = "drafting"
		t.Launch, t.Draft, t.Summary = nil, nil, nil
	}
}

// act carries out a validated turn. A refusal (a limit, a capability the
// workspace turned off) becomes the reply, so the person always reads what
// actually happened. Any other failure is returned and fails the reply; a
// resend retries, and the derived ids keep the retry from doing anything
// twice.
func (s *Service) act(ctx context.Context, job turnJob, in TurnInput, turn Turn, early *earlyStart) (turnResult, error) {
	switch turn.Action {
	case actionStart:
		return s.start(ctx, job, in, turn, early)
	case actionSteer:
		return s.steer(ctx, job, in, turn)
	case actionAsk:
		return turnResult{body: questionText(turn.Reply, *turn.Question)}, nil
	case actionRule:
		return s.proposeRule(ctx, job, turn)
	default:
		return turnResult{body: turn.Reply}, nil
	}
}

// start creates the job in this turn, or takes the one early already
// launched while the reply streamed. Its ids derive from the person's
// message, so a turn retried after a crash, or the same message resent, finds
// the job the first attempt created instead of starting a second.
func (s *Service) start(ctx context.Context, job turnJob, in TurnInput, turn Turn, early *earlyStart) (turnResult, error) {
	// Creating the job takes a moment after the plan has streamed; the
	// status says why the reply hasn't finished yet.
	s.hub.publish(job.threadID, Event{Type: eventStatus, replyID: job.replyID, Data: replyStatus{ReplyID: job.replyID, Status: "starting"}})
	spec, ln, launched, err := early.wait()
	if !launched {
		spec = *turn.Job
		ln, err = s.startJob(ctx, job, in, spec)
	}
	if err != nil {
		if !refused(err) {
			return turnResult{}, err
		}
		s.log.Info("threads: start refused", "thread_id", job.threadID, "error", err)
		return turnResult{body: refusalText(err), abandoned: true}, nil
	}
	return turnResult{body: planText(turn.Reply, spec), started: &ln, title: spec.Title}, nil
}

// startJob reserves the job's ids and creates it.
func (s *Service) startJob(ctx context.Context, job turnJob, in TurnInput, spec JobSpec) (launch, error) {
	draft := draftFor(spec, in.Capabilities)
	summary := &Summary{Title: spec.Title, Objective: spec.Objective, DoneWhen: spec.DoneWhen, Due: spec.Due, Mailbox: in.Mailbox}
	key := job.threadID + "|" + job.clientID
	ln := launch{AgentID: ids.Derived("agt", key, 0), MandateID: ids.Derived("mnd", key, 0)}
	thread, err := s.reserveLaunch(ctx, job, ln, draft, summary)
	if err != nil {
		return ln, err
	}
	return ln, s.launch(ctx, job.principal, thread, ln, draft, summary, job.clientID, dueBy(nil, draft.Due))
}

// earlyStart launches a start's job while the rest of its reply is still
// streaming, instead of after the model's call ends.
//
// One reply launches at most one job, and only from a spec that passed
// validateStart, the same check the finished call gets. Once launched, the
// job stands and the reply is not generated again, whatever the rest of the
// call turns out to be (malformed, cut off, carrying other fields, or even a
// different job): another attempt could only reword the sentence above the
// plan, never the job already running, and the plan shown is always the
// launched spec's. A spec that fails validation launches nothing, its attempt
// is corrected and retried as before, and the next attempt may launch.
type earlyStart struct {
	s   *Service
	ctx context.Context
	job turnJob

	mu    sync.Mutex
	begun bool
	spec  JobSpec
	// reply is the start's sentence when it arrived before its job.
	reply string
	ln    launch
	err   error
	done  chan struct{}
}

func (s *Service) newEarlyStart(ctx context.Context, job turnJob) *earlyStart {
	return &earlyStart{s: s, ctx: ctx, job: job, done: make(chan struct{})}
}

// begin launches turn's job if it is a valid start and nothing has launched
// yet. It runs on the model's stream, so the launch runs on its own goroutine;
// wait joins it.
func (e *earlyStart) begin(in TurnInput, turn Turn) {
	if validateStart(turn, in) != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.begun {
		return
	}
	e.begun, e.spec, e.reply = true, *turn.Job, turn.Reply
	go func() {
		defer close(e.done)
		ln, err := e.s.startJob(e.ctx, e.job, in, e.spec)
		e.mu.Lock()
		e.ln, e.err = ln, err
		e.mu.Unlock()
	}()
}

// started reports whether a job launched.
func (e *earlyStart) started() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.begun
}

// wait blocks until the launch, if any, has finished and returns it; launched
// is false when nothing launched.
func (e *earlyStart) wait() (spec JobSpec, ln launch, launched bool, err error) {
	if !e.started() {
		return JobSpec{}, launch{}, false, nil
	}
	<-e.done
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.spec, e.ln, true, e.err
}

// turn is the start the reply records once a job launched: the launched job
// under the finished call's sentence when that call is a valid start, else
// the sentence that streamed before the job, else a plain one.
func (e *earlyStart) turn(final Turn, err error) Turn {
	e.mu.Lock()
	defer e.mu.Unlock()
	reply := strings.TrimSpace(e.reply)
	if err == nil && final.Action == actionStart {
		reply = final.Reply
	}
	if reply == "" || len(reply) > 4000 {
		reply = "Here's the plan."
	}
	spec := e.spec
	return Turn{Action: actionStart, Reply: reply, Job: &spec}
}

// proposeRule writes the person's policy as a rule and hangs it on this
// reply, where they add it with one click. The rule writer is a second model
// call, so the status says what the reply is waiting on. A policy rules can't
// check, or one the workspace already has, is said in words instead.
func (s *Service) proposeRule(ctx context.Context, job turnJob, turn Turn) (turnResult, error) {
	sentence := strings.TrimSpace(turn.Rule.Sentence)
	if s.deps.Rules == nil {
		return turnResult{body: "I can't add rules from the chat here. Add “" + sentence + "” on the Rules page."}, nil
	}
	s.hub.publish(job.threadID, Event{Type: eventStatus, replyID: job.replyID, Data: replyStatus{ReplyID: job.replyID, Status: "writing_rule"}})
	_, err := s.deps.Rules.Propose(ctx, job.principal, job.threadID, job.replyID, sentence)
	var (
		cannot  *rulewriter.CannotError
		covered *ruleproposals.CoveredError
	)
	switch {
	case errors.As(err, &cannot):
		return turnResult{body: "I couldn't turn that into a rule Shadway can check. " + cannot.Reason}, nil
	case errors.As(err, &covered):
		return turnResult{body: "Your workspace already has a rule for that: “" + strings.TrimSuffix(covered.Sentence, ".") + ".”"}, nil
	case errors.Is(err, service.ErrNoRuleWriter):
		return turnResult{body: "I can't write rules from a sentence here. Add “" + sentence + "” on the Rules page."}, nil
	case err != nil:
		return turnResult{}, err
	}
	return turnResult{body: turn.Reply}, nil
}

// reserveLaunch saves the job's ids and configuration before anything is
// created, guarded by this reply, so a turn that dies mid-start leaves enough
// behind for the next one to finish it (see resumeLaunch).
func (s *Service) reserveLaunch(ctx context.Context, job turnJob, ln launch, draft Draft, summary *Summary) (storage.Thread, error) {
	rawLaunch, err := json.Marshal(ln)
	if err != nil {
		return storage.Thread{}, err
	}
	rawDraft, err := json.Marshal(draft)
	if err != nil {
		return storage.Thread{}, err
	}
	rawSummary, err := json.Marshal(summary)
	if err != nil {
		return storage.Thread{}, err
	}
	var thread storage.Thread
	err = s.deps.Store.UpdateThread(ctx, job.scope, job.threadID, func(tx *storage.ThreadTx) error {
		t := tx.Thread()
		if t.TurnID == nil || *t.TurnID != job.replyID || t.TurnError != nil {
			return errReplySuperseded
		}
		t.State, t.Launch, t.Draft, t.Summary = "launching", rawLaunch, rawDraft, rawSummary
		t.Version++
		t.UpdatedAt = s.now()
		thread = t
		return tx.Save(t)
	})
	return thread, err
}

// resumeLaunch finishes a start its turn didn't: it creates whatever the
// reservation names that doesn't exist yet and puts the thread live on it. A
// refusal returns the thread to a plain conversation.
func (s *Service) resumeLaunch(ctx context.Context, job turnJob, t storage.Thread) (storage.Thread, error) {
	ln, err := decodeLaunch(t.Launch)
	if err != nil || ln == nil {
		return t, err
	}
	draft, err := decodeDraft(t.Draft)
	if err != nil {
		return t, err
	}
	summary, err := decodeSummary(t.Summary)
	if err != nil {
		return t, err
	}
	if err := s.launch(ctx, job.principal, t, *ln, draft, summary, "", dueBy(nil, draft.Due)); err != nil {
		if !refused(err) {
			return t, err
		}
		if err := s.abandonLaunch(ctx, job, *ln, refusalText(err)); err != nil {
			return t, err
		}
	} else if _, err := s.finishLaunch(ctx, job.scope, job.threadID, *ln); err != nil {
		return t, err
	}
	thread, _, err := s.deps.Store.GetThread(ctx, job.scope, job.threadID)
	return thread, err
}

// abandonLaunch returns a refused reservation to a plain conversation and
// says why, so the person never waits on a job that will not start.
func (s *Service) abandonLaunch(ctx context.Context, job turnJob, ln launch, why string) error {
	return s.deps.Store.UpdateThread(ctx, job.scope, job.threadID, func(tx *storage.ThreadTx) error {
		t := tx.Thread()
		current, err := decodeLaunch(t.Launch)
		if err != nil || current == nil || *current != ln || t.State != "launching" {
			return err
		}
		now := s.now()
		if _, err := tx.Append(storage.ThreadMessage{
			ID: ids.Derived("msg", ln.MandateID, 1), Role: "assistant", Kind: "update", Body: why, CreatedAt: now,
		}); err != nil {
			return err
		}
		turnResult{abandoned: true}.apply(&t)
		t.Revision++
		t.Version++
		t.UpdatedAt = now
		return tx.Save(t)
	})
}

// draftFor is the configuration a job starts with. The job asks its opening
// questions itself, as cards with choices, and works on whatever doesn't
// depend on them; a capability the workspace lacks becomes one of those
// questions rather than a part of the job silently dropped.
func draftFor(spec JobSpec, catalog []Capability) Draft {
	questions := slices.Clone(spec.Questions)
	for _, name := range spec.Unavailable {
		what := name
		for _, c := range catalog {
			if c.Name == name && c.Description != "" {
				what = c.Description
			}
		}
		questions = append(questions, QuestionSpec{
			Text: fmt.Sprintf("%s isn't set up in this workspace, so I can't do that part yet. How should I continue?", upperFirst(what)),
			Choices: []ChoiceSpec{
				{Label: "Continue without it", Suggested: true},
				{Label: "Wait until it's set up"},
			},
		})
	}
	guidance := slices.Clone(spec.Guidance)
	if len(spec.Steps) > 0 {
		guidance = append(guidance, "The plan the person saw: "+strings.Join(spec.Steps, "; ")+".")
	}
	if len(questions) > 0 {
		guidance = append(guidance, openingQuestions(questions))
	}
	return Draft{
		Title: spec.Title, Objective: spec.Objective, Instructions: spec.Instructions,
		Capabilities: slices.Clone(spec.Capabilities), Apps: slices.Clone(spec.Apps), Effects: slices.Clone(spec.Effects),
		Connect: slices.Clone(spec.Connect), Guidance: guidance, DoneWhen: spec.DoneWhen, Due: spec.Due,
	}
}

func upperFirst(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

// openingQuestions tells the job to ask its questions first, with their
// choices, so the person sees them as cards within seconds of starting. They
// go through the job's own ask, not created here, so the job knows it asked
// and waits for the answers the same way it waits for any of its questions.
func openingQuestions(questions []QuestionSpec) string {
	var b strings.Builder
	b.WriteString("In your first turn, ask the person these questions with ask_person, offering exactly these choices, and keep working on everything that doesn't depend on the answers.")
	for i, q := range questions {
		b.WriteString(" ")
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString(") ")
		b.WriteString(q.Text)
		b.WriteString(" Choices: ")
		for j, c := range q.Choices {
			if j > 0 {
				b.WriteString("; ")
			}
			b.WriteString(c.Label)
			if c.Suggested {
				b.WriteString(" (suggested)")
			}
		}
		b.WriteString(".")
	}
	return b.String()
}

// planText is the reply a start shows: the model's opening sentence, then the
// plan rendered from the job itself, so what the person reads is exactly
// what the job was given.
func planText(reply string, spec JobSpec) string {
	var b strings.Builder
	b.WriteString(reply)
	b.WriteString("\n")
	for _, step := range spec.Steps {
		b.WriteString("\n- ")
		b.WriteString(strings.TrimSpace(step))
	}
	b.WriteString("\n\nDone when: ")
	b.WriteString(strings.TrimSpace(spec.DoneWhen))
	return b.String()
}

// questionText renders an ask: the sentence, then the question with its
// numbered choices. The person picks by number or answers in their own words.
func questionText(reply string, q QuestionSpec) string {
	var b strings.Builder
	b.WriteString(reply)
	if strings.TrimSpace(q.Text) != reply {
		b.WriteString("\n\n")
		b.WriteString(q.Text)
	}
	b.WriteString("\n")
	for i, c := range q.Choices {
		b.WriteString("\n")
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString(". ")
		b.WriteString(c.Label)
		if c.Suggested {
			b.WriteString(" (suggested)")
		}
	}
	return b.String()
}

// refusalText says why a job couldn't start, in words the person can act on.
func refusalText(err error) string {
	var (
		limit *workspacelimits.LimitError
		plan  *storage.PlanLimitError
		avail *service.CapabilityAvailabilityError
	)
	switch {
	case errors.As(err, &limit), errors.As(err, &plan):
		return "I couldn't start this job because the workspace is at its limit. Finish or cancel another job, or raise the limit in Billing, then ask again."
	case errors.As(err, &avail):
		what := serviceWords(avail.Name)
		if avail.Reason == service.CapabilityNotEnabled {
			return "I couldn't start this job because " + what + " isn't turned on for this workspace. Ask Shadway support to turn it on, then ask again."
		}
		return "I couldn't start this job because " + what + " isn't set up here yet. Nothing was sent."
	case errors.Is(err, service.ErrModelNotAllowed), errors.Is(err, service.ErrModelUnsupported):
		return "I couldn't start this job because the workspace's model settings don't allow it. An admin can change that in Settings."
	}
	return "I couldn't start this job. Nothing was sent. Ask again, and if it keeps failing, tell your admin."
}

// serviceWords names a built-in service the way a person would.
func serviceWords(capability string) string {
	family, _, _ := strings.Cut(capability, ".")
	switch family {
	case "browser":
		return "browsing the web"
	case "phone":
		return "phone calls"
	case "sms":
		return "text messages"
	case "email", "mailbox":
		return "sending email from Shadway"
	}
	return "a service this job needs"
}

// steer applies the changes to the running job at once: the person's own message
// is the authorization, and the job's rules still check everything it does.
func (s *Service) steer(ctx context.Context, job turnJob, in TurnInput, turn Turn) (turnResult, error) {
	var current struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(in.Job, &current); err != nil || current.ID == "" {
		return turnResult{}, fmt.Errorf("threads: read running job: %w", errors.Join(err, ErrInvalidState))
	}
	p := job.principal
	mandate, err := s.deps.Mandates.Mandate(ctx, p.OrgID, p.Mode, current.ID)
	if err != nil {
		return turnResult{}, err
	}
	// Answers go first: they are what the job is waiting on, and a pause in
	// the same message shouldn't hold the answer back from it.
	var notes []string
	for _, c := range turn.Changes {
		if c.Kind != changeAnswer {
			continue
		}
		note, err := s.answer(ctx, p, c, in.Questions)
		if err != nil {
			return turnResult{}, err
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	cmds, err := changeCommands(turn.Changes, turn.Reply, mandate)
	if err != nil {
		return turnResult{}, err
	}
	if len(notes) > 0 {
		// The reply was written assuming every answer would land; one that
		// didn't is said plainly instead.
		body := strings.Join(notes, " ")
		if len(cmds) > 0 {
			body += " I made the other changes you asked for."
		}
		turn.Reply = body
	}
	for i, cmd := range cmds {
		if cmd.Kind == changePause {
			s.awaitRun(ctx, p.OrgID, p.Mode, cmd.MandateID)
		}
		if err := s.execute(ctx, p, cmd); err != nil {
			switch {
			case s.reflects(ctx, p, cmd):
				// A retried turn whose first attempt already applied it.
			case refused(err):
				s.log.Info("threads: change refused", "thread_id", job.threadID, "kind", cmd.Kind, "error", err)
				if i == 0 {
					return turnResult{body: "I couldn't change the job: it isn't in a state that allows that right now. Nothing changed."}, nil
				}
				return turnResult{body: "I updated the job's instructions, but couldn't " + cmd.Kind + " it: it isn't in a state that allows that right now."}, nil
			default:
				return turnResult{}, err
			}
		} else {
			s.record(ctx, p, "sendThreadMessage", commandActions[cmd.Kind], "mandate", cmd.MandateID)
		}
	}
	return turnResult{body: turn.Reply}, nil
}

// answer settles one of the job's questions with the person's reply. The
// first answer from any channel wins; when another got there first, or the
// question is routed to someone else, the returned note says so and nothing
// changes. A retried turn finds its own earlier answer and reports nothing.
func (s *Service) answer(ctx context.Context, p reqctx.Principal, c ChangeSpec, open []OpenQuestion) (string, error) {
	headline := c.Question
	if i := slices.IndexFunc(open, func(q OpenQuestion) bool { return q.ID == c.Question }); i >= 0 {
		headline = open[i].Text
	}
	if s.deps.Decisions == nil {
		return "I couldn't record your answer to \"" + headline + "\" here. Answer it on the card below.", nil
	}
	decider := service.Decider{ActorID: p.ActorID, UserID: p.HumanUserID, Admin: p.OrgAdmin}
	answer := shadway.AskAnswer{ChoiceID: c.Choice, Text: c.Answer, Channel: shadway.AnswerChannelApp}
	if c.Choice != "" {
		answer.Text, answer.Note = "", c.Answer
	}
	row, err := s.deps.Decisions.AnswerDecision(ctx, p.OrgID, p.Mode, decider, c.Question, answer)
	switch {
	case errors.Is(err, service.ErrNotAssignee):
		return "\"" + headline + "\" is for someone else, so only they or an admin can answer it.", nil
	case errors.Is(err, storage.ErrNotFound):
		return "\"" + headline + "\" is no longer open, so your answer didn't change anything.", nil
	case err != nil:
		return "", err
	}
	var settled shadway.AskAnswer
	if row.Status == "approved" && json.Unmarshal(row.Answer, &settled) == nil && settled.AnsweredBy == p.ActorID {
		s.record(ctx, p, "sendThreadMessage", "approval.answered", "approval", row.ID)
		return "", nil
	}
	return "\"" + headline + "\" was already answered, so I kept that answer.", nil
}

// pauseWait bounds how long "stop" waits for a just-started job's run to go
// live. A pause is a request the run honors at its next boundary, so it is
// only legal once there is a run; that is normally well under a second.
const (
	pauseWait     = 5 * time.Second
	pausePollStep = 200 * time.Millisecond
)

// awaitRun waits, briefly, for a mandate still in created to start running,
// so "stop" said right after "start" pauses the job instead of being refused.
func (s *Service) awaitRun(ctx context.Context, orgID, mode, mandateID string) {
	deadline := s.now().Add(pauseWait)
	for {
		m, err := s.deps.Mandates.Mandate(ctx, orgID, mode, mandateID)
		if err != nil || m.Status != string(gen.MandateStatusCreated) || !s.now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pausePollStep):
		}
	}
}

// changeCommands are the mandate changes a steer makes: one configuration
// change for any guidance and deadline, then the pause, resume or cancel, so
// "email only, and carry on" resumes with the new instructions in place. The
// configuration starts from the job's current one and adds to it, so nothing
// the person set before is lost; authority is left out, which keeps it as is.
func changeCommands(changes []ChangeSpec, reason string, m storage.Mandate) ([]command, error) {
	var (
		out       []command
		lifecycle *command
		params    *gen.MandateConfigurationParams
	)
	for _, change := range changes {
		switch change.Kind {
		case changeAnswer:
			continue
		case changePause, changeResume, changeCancel:
			body, err := json.Marshal(struct {
				Reason string `json:"reason"`
			}{Reason: reason})
			if err != nil {
				return nil, err
			}
			lifecycle = &command{Kind: change.Kind, MandateID: m.ID, Body: body}
			continue
		}
		if params == nil {
			params = &gen.MandateConfigurationParams{
				ExpectedConfigVersion: int(m.ConfigVersion), Reason: reason, Confirmed: true,
				Guidance: slices.Clone(m.Guidance), Deadline: m.Deadline, ExpiresAt: m.ExpiresAt,
			}
			if params.Guidance == nil {
				params.Guidance = []string{}
			}
		}
		switch change.Kind {
		case changeGuidance:
			params.Guidance = append(params.Guidance, change.Guidance...)
		case changeDeadline:
			day, err := time.Parse(time.DateOnly, change.Deadline)
			if err != nil {
				return nil, ErrInvalidReply
			}
			end := day.Add(24*time.Hour - time.Second)
			params.Deadline = &end
		}
	}
	if params != nil {
		body, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		out = append(out, command{Kind: "configuration", MandateID: m.ID, Body: body})
	}
	if lifecycle != nil {
		out = append(out, *lifecycle)
	}
	return out, nil
}
