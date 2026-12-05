package threads

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mandateview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// maxGenerationAttempts bounds retries of a malformed or invalid model reply
// inside one reply. The reply timeout still applies across all attempts.
const maxGenerationAttempts = 3

// textFlushInterval is the longest streamed text waits before it is
// published, and textFlushBytes the most it collects first. Batching keeps a
// token-per-event model from turning into a frame per token on every stream.
const (
	textFlushInterval = 50 * time.Millisecond
	textFlushBytes    = 256
)

// errReplySuperseded means the row no longer names this reply: a resend
// restarted it elsewhere after this process was presumed gone.
var errReplySuperseded = errors.New("threads: reply superseded")

// turnJob is one accepted reply to run.
type turnJob struct {
	// principal is the person who sent the message. A turn that starts or
	// steers a job acts as them, exactly as the endpoints would.
	principal reqctx.Principal
	scope     storage.ThreadScope
	threadID  string
	replyID   string
	clientID  string
	message   string
}

// run generates one reply, carries out what it does, and records both. It
// runs detached from the request that accepted it, under the service's root
// context.
func (s *Service) run(job turnJob) {
	defer s.release(job.scope.OrgID)
	started := s.now()
	ctx, cancel := context.WithTimeout(s.root, s.limits.ReplyTimeout)
	defer cancel()

	in, err := s.prepare(ctx, job)
	if err != nil && s.root.Err() != nil {
		s.interrupted(job)
		return
	}
	if err != nil {
		s.log.Warn("threads: reply context unavailable", "thread_id", job.threadID, "reply_id", job.replyID, "error", err)
		s.failReply(job, codeContextUnavailable)
		return
	}
	out := newReplyWriter(s.hub, job.threadID, job.replyID)
	early := s.newEarlyStart(ctx, job)
	// A launch never outlives its reply, on any path out of here.
	defer early.wait()
	var turn Turn
	for attempt := 1; ; attempt++ {
		preview, attemptIn := out.preview(), in
		preview.job = func(t Turn) { early.begin(attemptIn, t) }
		turn, err = s.generate(ctx, in, preview)
		// A job launched from a validated spec stands; see earlyStart.
		if early.started() {
			turn, err = early.turn(turn, err), nil
			break
		}
		// A promise without work is rejected so the model can start the job
		// instead; if it still won't, the reply is better shown than lost.
		if errors.Is(err, errPromise) && attempt == maxGenerationAttempts {
			s.log.Warn("threads: reply promises work without starting it", "thread_id", job.threadID, "reply_id", job.replyID)
			err = nil
		}
		// One sample can be malformed or break the contract; the next
		// usually conforms. reset tells readers to drop the text shown so far.
		if !retriableModelError(err) || attempt == maxGenerationAttempts || ctx.Err() != nil {
			break
		}
		s.log.Warn("threads: reply retried", "thread_id", job.threadID, "reply_id", job.replyID, "attempt", attempt, "error", err)
		in.Correction = correctionFor(err)
		out.reset()
	}
	if err == nil {
		err = out.flush()
	}
	out.stop()
	var result turnResult
	if err == nil {
		result, err = s.act(ctx, job, in, turn, early)
	}
	if err != nil {
		if s.root.Err() != nil {
			s.interrupted(job)
			return
		}
		s.log.Warn("threads: reply failed", "thread_id", job.threadID, "reply_id", job.replyID,
			"duration_ms", s.now().Sub(started).Milliseconds(), "deadline_exceeded", errors.Is(err, context.DeadlineExceeded), "error", err)
		s.failReply(job, codeGenerationFailed)
		return
	}
	s.finishReply(job, result)
	s.log.Info("threads: reply completed", "thread_id", job.threadID, "reply_id", job.replyID,
		"action", turn.Action, "duration_ms", s.now().Sub(started).Milliseconds())
}

// interrupted ends a reply that Stop cancelled. Stop records every
// interrupted reply in one write, so this only tells the reply's readers.
func (s *Service) interrupted(job turnJob) {
	s.hub.finish(job.threadID, job.replyID, Event{Type: eventError, replyID: job.replyID,
		Data: replyError{ReplyID: job.replyID, Code: codeInterrupted, Message: replyErrorMessage(codeInterrupted)}})
}

// correctionFor tells the model what to fix. A capability the workspace
// can't use is the common case: the model guesses a plausible name instead of
// choosing from the catalog, and asking again unchanged guesses again.
func correctionFor(err error) string {
	if errors.Is(err, ErrInvalidCapability) {
		return err.Error() + ". Use only names listed in availableCapabilities with available=true. If the job needs one marked available=false, put it in unavailable."
	}
	return "it broke the respond contract (" + err.Error() + "). Fix that and answer again."
}

// retriableModelError reports whether a failed generation is worth asking for
// again. An unparseable response and a reply that parses but breaks the
// contract are both properties of one sample.
func retriableModelError(err error) bool {
	var modelErr *modeldriver.Error
	if errors.As(err, &modelErr) && modelErr.Class == modeldriver.ClassMalformedResponse {
		return true
	}
	return errors.Is(err, ErrInvalidReply) || errors.Is(err, ErrInvalidCapability)
}

// prepare reads what the turn needs. The accepted message is passed on its
// own, not repeated in the history.
func (s *Service) prepare(ctx context.Context, job turnJob) (TurnInput, error) {
	thread, stored, err := s.deps.Store.GetThread(ctx, job.scope, job.threadID)
	if err != nil {
		return TurnInput{}, err
	}
	// A start whose turn died after reserving its job finishes first, so the
	// person's next message steers that job rather than starting a second.
	if thread.State == "launching" {
		if thread, err = s.resumeLaunch(ctx, job, thread); err != nil {
			return TurnInput{}, err
		}
	}
	history := make([]Message, 0, len(stored))
	for _, m := range stored {
		if m.ID == job.clientID {
			continue
		}
		history = append(history, modelMessage(m))
	}
	in := TurnInput{
		ThreadID: job.threadID, Summary: conversationMemory(history), Messages: history,
		Message: job.message, Today: s.now().Format("Monday 2006-01-02"),
	}
	if thread.MandateID != nil {
		mandate, err := s.deps.Mandates.Mandate(ctx, job.scope.OrgID, job.scope.Mode, *thread.MandateID)
		if err != nil {
			return TurnInput{}, err
		}
		view, err := mandateview.Project(mandate)
		if err != nil {
			return TurnInput{}, err
		}
		raw, err := json.Marshal(view)
		if err != nil {
			return TurnInput{}, err
		}
		if previous, finished := finishedJob(raw); finished {
			in.Previous = followUpContext("", previous)
		} else {
			progress, _, err := s.jobView(ctx, job.scope.OrgID, job.scope.Mode, *thread.MandateID)
			if err != nil {
				return TurnInput{}, err
			}
			if in.Job, err = withProgress(raw, progress); err != nil {
				return TurnInput{}, err
			}
			if in.Questions, err = s.openQuestions(ctx, job.scope.OrgID, job.scope.Mode, *thread.MandateID); err != nil {
				return TurnInput{}, err
			}
		}
	}
	if err := s.workspaceFacts(ctx, job, &in); err != nil {
		return TurnInput{}, err
	}
	return in, nil
}

// workspaceFacts reads the catalog, mailbox and apps a turn may plan with.
// The catalog read is cached and shared; the others degrade to none on
// failure, because a turn without them is still correct, only less capable,
// and Start reads them fresh anyway.
func (s *Service) workspaceFacts(ctx context.Context, job turnJob, in *TurnInput) error {
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		mailbox, err := s.connectedMailbox(ctx, job.scope.OrgID, job.scope.Mode, job.scope.OwnerActorID)
		if err != nil {
			s.log.Warn("threads: mailbox lookup failed", "thread_id", job.threadID, "error", err)
		}
		in.Mailbox = mailbox
	}()
	go func() {
		defer wg.Done()
		in.Apps = s.connectedApps(ctx, job)
	}()
	go func() {
		defer wg.Done()
		in.Connectable = s.connectableApps(ctx, job)
	}()
	capabilities, err := s.capabilities(ctx, job.scope.OrgID, job.scope.Mode)
	wg.Wait()
	in.Capabilities = capabilities
	return err
}

// connectableApps lists the apps the workspace could connect for a job.
func (s *Service) connectableApps(ctx context.Context, job turnJob) []ConnectedApp {
	if s.deps.Apps == nil {
		return nil
	}
	apps, err := s.deps.Apps.Connectable(ctx, job.scope.OrgID, job.scope.Mode)
	if err != nil {
		s.log.Warn("threads: connectable apps lookup failed", "thread_id", job.threadID, "error", err)
		return nil
	}
	return apps
}

// connectedApps lists the workspace's connected apps for a job.
func (s *Service) connectedApps(ctx context.Context, job turnJob) []ConnectedApp {
	if s.deps.Apps == nil {
		return nil
	}
	apps, err := s.deps.Apps.Connected(ctx, job.scope.OrgID, job.scope.Mode)
	if err != nil {
		s.log.Warn("threads: connected apps lookup failed", "thread_id", job.threadID, "error", err)
		return nil
	}
	return apps
}

// generate runs one model attempt and validates it against the conversation.
func (s *Service) generate(ctx context.Context, in TurnInput, preview replyPreview) (Turn, error) {
	turn, err := s.deps.Model.Respond(ctx, in, preview)
	if err != nil {
		return Turn{}, err
	}
	return turn, validateTurn(turn, in)
}

// finishReply records the reply and what its turn changed in one write,
// guarded by the reply id, then tells the thread's readers.
func (s *Service) finishReply(job turnJob, result turnResult) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.root), 5*time.Second)
	defer cancel()
	// Relay the reply's text before the save announces the result.
	s.flushRelay(ctx)
	var (
		thread  gen.Thread
		version int64
	)
	err := s.deps.Store.UpdateThread(ctx, job.scope, job.threadID, func(tx *storage.ThreadTx) error {
		t := tx.Thread()
		if t.TurnID == nil || *t.TurnID != job.replyID || t.TurnError != nil {
			return errReplySuperseded
		}
		now := s.now()
		if _, err := tx.Append(storage.ThreadMessage{
			ID: job.replyID, Role: "assistant", Kind: "message", Body: result.body, ReplyTo: &job.clientID, CreatedAt: now,
		}); err != nil {
			return err
		}
		result.apply(&t)
		t.TurnID, t.TurnClientID, t.TurnStartedAt, t.TurnOwner, t.TurnError = nil, nil, nil, nil, nil
		t.Revision++
		t.Version++
		t.UpdatedAt = now
		if err := tx.Save(t); err != nil {
			return err
		}
		messages, err := tx.Messages()
		if err != nil {
			return err
		}
		thread, err = threadView(t, messages)
		version = t.Version
		return err
	})
	switch {
	case err == nil:
		s.attach(ctx, job.scope, &thread)
		s.hub.finish(job.threadID, job.replyID, Event{Type: eventDone, replyID: job.replyID, version: version,
			Data: replyDone{ReplyID: job.replyID, Thread: thread}})
	case errors.Is(err, errReplySuperseded):
		s.hub.finish(job.threadID, job.replyID, Event{Type: eventError, replyID: job.replyID,
			Data: replyError{ReplyID: job.replyID, Code: codeReplyReplaced, Message: replyErrorMessage(codeReplyReplaced)}})
	case errors.Is(err, storage.ErrProtectedContent):
		s.failReply(job, codeProtectedContent)
	default:
		// The row still names this reply as running here; once the hub
		// forgets it, a resend finds it stale and restarts it.
		s.log.Error("threads: save reply", "thread_id", job.threadID, "reply_id", job.replyID, "error", err)
		s.hub.finish(job.threadID, job.replyID, Event{Type: eventError, replyID: job.replyID,
			Data: replyError{ReplyID: job.replyID, Code: codeReplyNotSaved, Message: replyErrorMessage(codeReplyNotSaved)}})
	}
}

func (s *Service) failReply(job turnJob, code string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.root), 5*time.Second)
	defer cancel()
	s.flushRelay(ctx)
	var thread *gen.Thread
	var version int64
	err := s.deps.Store.UpdateThread(ctx, job.scope, job.threadID, func(tx *storage.ThreadTx) error {
		t := tx.Thread()
		if t.TurnID == nil || *t.TurnID != job.replyID || t.TurnError != nil {
			return errReplySuperseded
		}
		t.TurnError, t.TurnOwner = &code, nil
		t.Version++
		t.UpdatedAt = s.now()
		if err := tx.Save(t); err != nil {
			return err
		}
		messages, err := tx.Messages()
		if err != nil {
			return err
		}
		view, err := threadView(t, messages)
		if err != nil {
			return err
		}
		thread, version = &view, t.Version
		return nil
	})
	if err != nil && !errors.Is(err, errReplySuperseded) {
		s.log.Error("threads: record failed reply", "thread_id", job.threadID, "reply_id", job.replyID, "error", err)
	}
	s.attach(ctx, job.scope, thread)
	s.hub.finish(job.threadID, job.replyID, Event{Type: eventError, replyID: job.replyID, version: version,
		Data: replyError{ReplyID: job.replyID, Code: code, Message: replyErrorMessage(code), Thread: thread}})
}

// applyDraft folds a validated drafting reply into the thread. Ordinary chat
// leaves the draft and its card as they were.

func modelMessage(m storage.ThreadMessage) Message {
	out := Message{ID: m.ID, Seq: m.Seq, Role: m.Role, Kind: m.Kind, Text: m.Body, CreatedAt: m.CreatedAt}
	if m.ReplyTo != nil {
		out.ReplyTo = *m.ReplyTo
	}
	return out
}

// replyWriter publishes a reply's text in small batches. A batch never waits
// on the next delta: a model often writes a few words, then spends seconds on
// tool arguments, and those words must not sit unshown until it resumes. A
// ticker flushes whatever is pending; the mutex serializes it with the
// model's stream callback.
type replyWriter struct {
	hub      *hub
	threadID string
	replyID  string

	mu      sync.Mutex
	pending string
	written int

	done    chan struct{}
	stopped chan struct{}
	once    sync.Once
}

func newReplyWriter(h *hub, threadID, replyID string) *replyWriter {
	w := &replyWriter{hub: h, threadID: threadID, replyID: replyID, done: make(chan struct{}), stopped: make(chan struct{})}
	go w.tick()
	return w
}

func (w *replyWriter) tick() {
	defer close(w.stopped)
	ticker := time.NewTicker(textFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			w.mu.Lock()
			w.flushLocked()
			w.mu.Unlock()
		}
	}
}

func (w *replyWriter) preview() replyPreview {
	return replyPreview{text: w.text, reset: w.reset}
}

func (w *replyWriter) text(delta string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.written += len(delta)
	if w.written > 12000 {
		return ErrInvalidReply
	}
	w.pending += delta
	if len(w.pending) >= textFlushBytes {
		w.flushLocked()
	}
	return nil
}

func (w *replyWriter) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending, w.written = "", 0
	w.hub.publish(w.threadID, Event{Type: eventReset, replyID: w.replyID, Data: replyRef{ReplyID: w.replyID}})
}

func (w *replyWriter) flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushLocked()
	return nil
}

func (w *replyWriter) flushLocked() {
	if w.pending == "" {
		return
	}
	w.hub.publish(w.threadID, Event{Type: eventText, replyID: w.replyID, Data: textDelta{ReplyID: w.replyID, Delta: w.pending}})
	w.pending = ""
}

// stop ends the ticker and waits for it, so no text lands after the reply's
// final event.
func (w *replyWriter) stop() {
	w.once.Do(func() { close(w.done) })
	<-w.stopped
}
