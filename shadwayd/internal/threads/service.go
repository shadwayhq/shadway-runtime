package threads

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelpolicy"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// The runtime services a thread calls. Each is satisfied by the service the
// matching public endpoint uses, so a thread validates and records exactly as
// that endpoint would.
type (
	CapabilityLister interface {
		ListCapabilities(ctx context.Context, orgID, mode string, limit int, after string) (service.CapabilityPage, error)
	}
	SourceLister interface {
		List(ctx context.Context, orgID, mode string, limit int, after string) (service.SourcePage, error)
	}
	AgentService interface {
		Agent(ctx context.Context, orgID, mode, id string) (storage.Agent, error)
		CreateAgent(ctx context.Context, orgID, mode string, n service.NewAgent) (storage.Agent, error)
	}
	MandateService interface {
		Mandate(ctx context.Context, orgID, mode, id string) (storage.Mandate, error)
		CreateMandate(ctx context.Context, orgID, mode, actorID string, n service.NewMandate) (storage.Mandate, error)
		PauseMandate(ctx context.Context, orgID, mode, id, reason string) (storage.Mandate, error)
		ResumeMandate(ctx context.Context, orgID, mode, id, reason string) (storage.Mandate, error)
		CancelMandate(ctx context.Context, orgID, mode, id, reason string) (storage.Mandate, error)
		UpdateConfiguration(ctx context.Context, orgID, mode, actorID, mandateID string, input gen.MandateConfigurationParams) (storage.Mandate, error)
	}
	EventReader interface {
		MandateEventsAfter(ctx context.Context, orgID, mode, mandateID string, afterSeq int64, limit int32) ([]storage.Event, error)
	}
	PolicyReader interface {
		Policy(ctx context.Context, orgID string) (modelpolicy.Policy, error)
	}
	// Waker wakes a stream when another process saves a change to a thread.
	// Satisfied by *wakehub.Hub.
	Waker interface {
		Subscribe(key string) (wake <-chan struct{}, cancel func())
	}
)

// Deps are what a Service is built over.
type Deps struct {
	Store        *storage.Store
	Capabilities CapabilityLister
	Sources      SourceLister
	// Inboxes finds the inbox the person drafting or starting a job connected.
	// Nil offers no mailbox, so a job never borrows a teammate's inbox.
	Inboxes  InboxOwners
	Agents   AgentService
	Mandates MandateService
	Events   EventReader
	// ModelPolicy supplies a workspace's default model for the agents a
	// thread launches. Nil runs them on ExecutionModel.
	ModelPolicy PolicyReader
	// Model is the chat model. Nil leaves threads readable but unable to
	// reply or narrate; sending a message then reports ErrUnavailable.
	Model *Model
	// ExecutionModel is the model launched agents run on when the workspace
	// policy names no default.
	ExecutionModel string
	// Relay is optional. With it, a reply's live events reach thread streams
	// served by other processes; without it they see the saved snapshots only.
	Relay Relay
	// Waker is optional. With it, a stream learns of another process's change
	// from a notification and StreamPoll defaults to a 15s backstop; without
	// it, StreamPoll defaults to one second.
	Waker Waker
	// Actions registers the runtime capabilities a job with apps finds and
	// runs actions through, in a workspace's catalog, before a job is granted
	// them. Nil leaves jobs without found actions.
	Actions interface {
		Ensure(ctx context.Context, orgID, mode string) error
	}
	// Decisions answers a running job's questions from the conversation,
	// through the same transaction as every other channel. Nil leaves
	// questions to the cards and the Needs you page.
	Decisions Decisions
	// Rules writes a standing policy the person states as a workspace rule
	// they can add from the chat. Nil answers such a message in words.
	Rules RuleProposer
	// Grants is the same add-on and provider check a start runs, so the chat
	// never plans a job with a service the start would refuse. Nil trusts the
	// catalog alone.
	Grants service.CapabilityGrantChecker
	// Apps lists the workspace's connected apps, which a job may be given
	// reach over. Nil leaves jobs without apps.
	Apps   Apps
	Logger *slog.Logger
	Now    func() time.Time
	Limits Limits
}

// Decisions settles a job's open questions. *service.Approvals satisfies it.
type Decisions interface {
	AnswerDecision(ctx context.Context, orgID, mode string, decider service.Decider, id string, answer shadway.AskAnswer) (storage.Approval, error)
}

// RuleProposer writes a rule from a sentence and records it on the reply that
// offers it. *ruleproposals.Service satisfies it.
type RuleProposer interface {
	Propose(ctx context.Context, p reqctx.Principal, threadID, messageID, sentence string) (storage.RuleProposal, error)
}

// Limits bound what one process takes on. Zero fields take the defaults.
type Limits struct {
	// Replies caps replies running in this process at once, and
	// RepliesPerOrg caps one workspace's share of them. A reply spends its
	// time waiting on the model, so these are sized for concurrent people,
	// not CPU.
	Replies       int
	RepliesPerOrg int
	// ReplyTimeout bounds one reply, retries included.
	ReplyTimeout time.Duration
	// StaleAfter is how old a reply another process owns must be before a
	// resend may restart it. It sits above ReplyTimeout, so a live reply is
	// never restarted under its owner.
	StaleAfter time.Duration
	// StreamPoll is how often a stream checks whether another process
	// changed the thread, as the only signal or as the backstop behind a
	// Waker; Heartbeat is how long a quiet stream waits before
	// a keep-alive comment.
	StreamPoll time.Duration
	Heartbeat  time.Duration
	// Narration pacing: NarrationPoll is the narrator's tick, a thread is
	// narrated once its events have been quiet for NarrationQuiet or pending
	// for NarrationMax, and a claim lasts NarrationLease.
	NarrationPoll  time.Duration
	NarrationQuiet time.Duration
	NarrationMax   time.Duration
	NarrationLease time.Duration
}

// limits applies the defaults, with a slower stream poll when a Waker stands
// in front of it.
func (d Deps) limits() Limits {
	l := d.Limits
	if d.Waker != nil && l.StreamPoll <= 0 {
		l.StreamPoll = 15 * time.Second
	}
	return l.withDefaults()
}

func (l Limits) withDefaults() Limits {
	orDuration := func(d, fallback time.Duration) time.Duration {
		if d <= 0 {
			return fallback
		}
		return d
	}
	if l.Replies <= 0 {
		l.Replies = 32
	}
	if l.RepliesPerOrg <= 0 {
		l.RepliesPerOrg = 8
	}
	l.ReplyTimeout = orDuration(l.ReplyTimeout, 85*time.Second)
	l.StaleAfter = orDuration(l.StaleAfter, 2*time.Minute)
	l.StreamPoll = orDuration(l.StreamPoll, time.Second)
	l.Heartbeat = orDuration(l.Heartbeat, 15*time.Second)
	// A job's first update is what tells the person it is working, so these
	// sit just above a burst's spacing rather than at whole seconds. A pass is
	// one indexed read of the threads still due; a half-second tick keeps that
	// to two a second per process while adding at most 500 ms to the quiet.
	l.NarrationPoll = orDuration(l.NarrationPoll, 500*time.Millisecond)
	l.NarrationQuiet = orDuration(l.NarrationQuiet, 600*time.Millisecond)
	l.NarrationMax = orDuration(l.NarrationMax, 3*time.Second)
	l.NarrationLease = orDuration(l.NarrationLease, time.Minute)
	return l
}

// Service runs threads for one process.
type Service struct {
	// gate stops a superseded runtime narrating: the active one does.
	gate   *workgate.Gate
	deps   Deps
	limits Limits
	log    *slog.Logger
	now    func() time.Time
	// boot identifies this process. It owns the replies it runs and prefixes
	// its stream event ids.
	boot string
	hub  *hub

	// root outlives every request: a reply keeps running when the
	// connection that asked for it closes. Stop cancels it.
	root   context.Context
	cancel context.CancelFunc
	turns  sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	running int
	perOrg  map[string]int

	catalogMu      sync.Mutex
	catalog        map[catalogKey]catalogEntry
	catalogPending map[catalogKey]chan struct{}

	streamsDone chan struct{}
	streamsOnce sync.Once

	// relayOut queues local reply events for the relay sender; relayCancel
	// ends the relay subscription. Both are unset without a Relay.
	relayOut    chan relayItem
	relayCancel func()

	startOnce sync.Once
	stopOnce  sync.Once
	bgStop    chan struct{}
	bg        sync.WaitGroup
}

// New builds the thread service. Call Start to run its background loops and
// Stop to end them.
func New(d Deps) (*Service, error) {
	if d.Store == nil || d.Capabilities == nil || d.Sources == nil || d.Agents == nil || d.Mandates == nil || d.Events == nil {
		return nil, errors.New("threads: store and runtime services are required")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	root, cancel := context.WithCancel(context.Background())
	boot := ids.New("boot")
	s := &Service{
		deps: d, limits: d.limits(), log: d.Logger, now: func() time.Time { return d.Now().UTC() },
		boot: boot, hub: newHub(boot, d.Now),
		root: root, cancel: cancel, perOrg: make(map[string]int),
		catalog: make(map[catalogKey]catalogEntry), catalogPending: make(map[catalogKey]chan struct{}),
		streamsDone: make(chan struct{}), bgStop: make(chan struct{}),
	}
	if d.Relay != nil {
		s.relayOut = make(chan relayItem, relayBuffer)
		s.hub.relay = s.enqueueRelay
	}
	return s, nil
}

// SendInput is one message a person sends.
type SendInput struct {
	Message         string
	ClientMessageID string
	// ExpectedRevision is the revision the person was looking at. Creating a
	// thread ignores it.
	ExpectedRevision int
}

// Reply is an accepted message: the thread as saved and the reply's events.
type Reply struct {
	Thread gen.Thread
	// ReplyID names the reply the events belong to. Replayed means the
	// message was answered before; Thread already holds the answer and no
	// events follow.
	ReplyID  string
	Replayed bool
	// Position is the stream position Thread stands for, and CatchUp is the
	// text a reply already running in this process has written so far.
	Position string
	CatchUp  []Event
	sub      *subscription
}

// Events delivers the reply's events and everything else the thread emits.
// It is nil for a replayed reply.
func (r *Reply) Events() <-chan Event {
	if r.sub == nil {
		return nil
	}
	return r.sub.Events()
}

// Close stops following the reply. The reply itself keeps running.
func (r *Reply) Close() {
	if r.sub != nil {
		r.sub.Close()
	}
}

// Scope is the threads a principal may touch: its own, in its workspace and
// mode. An API key's machine actor and each person in a workspace have
// separate threads.
func Scope(p reqctx.Principal) storage.ThreadScope {
	return storage.ThreadScope{OrgID: p.OrgID, Mode: p.Mode, OwnerActorID: p.ActorID}
}

// List returns a page of the principal's threads, most recently updated first.
func (s *Service) List(ctx context.Context, p reqctx.Principal, limit int, after string) (gen.ThreadList, error) {
	var afterUpdated *time.Time
	var afterID *string
	if after != "" {
		t, id, err := cursor.Decode(after)
		if err != nil {
			return gen.ThreadList{}, service.ErrInvalidCursor
		}
		afterUpdated, afterID = &t, &id
	}
	rows, err := s.deps.Store.ListThreads(ctx, Scope(p), int32(limit+1), afterUpdated, afterID)
	if err != nil {
		return gen.ThreadList{}, err
	}
	list := gen.ThreadList{Object: gen.ThreadListObjectList, Data: make([]gen.ThreadSummary, 0, min(len(rows), limit))}
	for i, row := range rows {
		if i == limit {
			last := rows[limit-1]
			next := cursor.Encode(last.UpdatedAt, last.ID)
			list.HasMore, list.NextCursor = true, &next
			break
		}
		list.Data = append(list.Data, summaryView(row))
	}
	return list, nil
}

// Get returns one of the principal's threads.
func (s *Service) Get(ctx context.Context, p reqctx.Principal, id string) (gen.Thread, error) {
	view, _, err := s.get(ctx, Scope(p), id)
	return view, err
}

func (s *Service) get(ctx context.Context, scope storage.ThreadScope, id string) (gen.Thread, int64, error) {
	thread, messages, err := s.deps.Store.GetThread(ctx, scope, id)
	if err != nil {
		return gen.Thread{}, 0, err
	}
	view, err := threadView(thread, messages)
	if err != nil {
		return gen.Thread{}, 0, err
	}
	s.attach(ctx, scope, &view)
	return view, thread.Version, nil
}

// Create starts a thread with its first message. A retry with the same client
// message id finds the thread the first attempt created.
func (s *Service) Create(ctx context.Context, p reqctx.Principal, in SendInput) (*Reply, error) {
	if err := validateSend(in); err != nil {
		return nil, err
	}
	n := storage.NewThread{ID: ids.New("thr"), ClientID: in.ClientMessageID, Title: threadTitle(in.Message)}
	return s.accept(ctx, p, func(fn func(*storage.ThreadTx) error) error {
		return s.deps.Store.CreateThread(ctx, Scope(p), n, fn)
	}, in, true)
}

// Send adds a message to a thread and starts Shadway's reply.
func (s *Service) Send(ctx context.Context, p reqctx.Principal, threadID string, in SendInput) (*Reply, error) {
	if err := validateSend(in); err != nil {
		return nil, err
	}
	if in.ExpectedRevision < 0 || in.ExpectedRevision > maxRevision {
		return nil, invalidInput("expected_revision", "expected_revision is out of range.")
	}
	return s.accept(ctx, p, func(fn func(*storage.ThreadTx) error) error {
		return s.deps.Store.UpdateThread(ctx, Scope(p), threadID, fn)
	}, in, false)
}

// maxRevision is the contract's ceiling on a revision.
const maxRevision = 2147483646

func validateSend(in SendInput) error {
	if strings.TrimSpace(in.Message) == "" || utf8.RuneCountInString(in.Message) > 12000 {
		return invalidInput("message", "message must hold 1 to 12,000 characters.")
	}
	if !validClientMessageID(in.ClientMessageID) {
		return invalidInput("client_message_id", "client_message_id must be 8 to 128 letters, digits, underscores, or hyphens.")
	}
	return nil
}

func validClientMessageID(id string) bool {
	if len(id) < 8 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

type acceptOutcome int

const (
	outcomeStarted acceptOutcome = iota + 1
	outcomeReattached
	outcomeReplayed
)

// accept records a message and decides what happens to its reply, all under
// the thread's row lock: a new message starts a reply; a resend of an answered
// message replays the answer; a resend of a reply running here reattaches; a
// resend of a failed reply, or of one whose process is gone, restarts it.
//
// Capacity is taken before the lock and given back unless a reply starts, so a
// refused request writes nothing and holds no connection.
func (s *Service) accept(ctx context.Context, p reqctx.Principal, inTx func(func(*storage.ThreadTx) error) error, in SendInput, create bool) (*Reply, error) {
	if s.deps.Model == nil {
		return nil, ErrUnavailable
	}
	if err := s.admit(p.OrgID); err != nil {
		return nil, err
	}
	var (
		outcome  acceptOutcome
		reply    Reply
		job      turnJob
		began    string
		threadID string
		version  int64
	)
	err := inTx(func(tx *storage.ThreadTx) error {
		t := tx.Thread()
		threadID = t.ID
		now := s.now()
		existing, err := tx.Message(in.ClientMessageID)
		switch {
		case err == nil:
			if existing.Role != "user" || existing.Body != in.Message {
				return ErrIdempotency
			}
			answer, err := tx.ReplyTo(in.ClientMessageID)
			if err == nil {
				outcome, reply.ReplyID = outcomeReplayed, answer.ID
				break
			}
			if !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			// Only the latest message can still be waiting on a reply; an
			// older unanswered one was superseded by a newer message.
			if t.TurnClientID == nil || *t.TurnClientID != in.ClientMessageID {
				return ErrRevisionConflict
			}
			if replyRunning(t) && !s.stale(t, now) {
				if !s.ownsReply(t) {
					return ErrReplyInProgress
				}
				outcome, reply.ReplyID = outcomeReattached, *t.TurnID
				break
			}
		case errors.Is(err, storage.ErrNotFound):
			if !create && t.Revision != in.ExpectedRevision {
				return ErrRevisionConflict
			}
			if replyRunning(t) && !s.stale(t, now) {
				return ErrReplyInProgress
			}
			// A thread left launching by a turn that died is accepted: the
			// turn's prepare finishes that start before anything else.
			if _, err := tx.Append(storage.ThreadMessage{
				ID: in.ClientMessageID, Role: "user", Kind: "message", Body: in.Message, CreatedAt: now,
			}); err != nil {
				return err
			}
			t.Revision++
		default:
			return err
		}
		if outcome == 0 {
			outcome = outcomeStarted
			reply.ReplyID = ids.New("msg")
			// Registered before the commit, so a resend racing this one on
			// this process finds the reply running rather than stale.
			s.hub.begin(t.ID, reply.ReplyID)
			began = reply.ReplyID
			t.TurnID, t.TurnClientID, t.TurnStartedAt = &reply.ReplyID, &in.ClientMessageID, &now
			t.TurnOwner, t.TurnError = &s.boot, nil
			t.Version++
			t.UpdatedAt = now
			if err := tx.Save(t); err != nil {
				return err
			}
			job = turnJob{
				principal: p,
				scope:     storage.ThreadScope{OrgID: t.OrgID, Mode: t.Mode, OwnerActorID: t.OwnerActorID},
				threadID:  t.ID, replyID: reply.ReplyID, clientID: in.ClientMessageID, message: in.Message,
			}
		}
		messages, err := tx.Messages()
		if err != nil {
			return err
		}
		if reply.Thread, err = threadView(t, messages); err != nil {
			return err
		}
		version = t.Version
		// Subscribing under the row lock means the reply's final event,
		// which is published only after its own locked write, cannot slip
		// past this stream.
		if outcome != outcomeReplayed {
			sub, position, _, _, catchUp := s.hub.subscribe(t.ID, "")
			reply.sub, reply.Position, reply.CatchUp = sub, position, catchUp
		}
		return nil
	})
	if err != nil || outcome != outcomeStarted {
		s.release(p.OrgID)
	}
	if err != nil {
		if began != "" {
			s.hub.abort(threadID, began)
		}
		reply.Close()
		return nil, err
	}
	reply.Replayed = outcome == outcomeReplayed
	s.attach(ctx, Scope(p), &reply.Thread)
	if outcome == outcomeStarted {
		// Other readers of the thread (another tab, say) see the message and
		// the reply it started without waiting for their next poll.
		s.hub.publish(threadID, Event{Type: eventThread, Data: reply.Thread, version: version})
		go s.run(job)
	}
	return &reply, nil
}

// replyRunning reports whether the thread has a reply that has not failed.
func replyRunning(t storage.Thread) bool {
	return t.TurnID != nil && t.TurnError == nil
}

func (s *Service) ownsReply(t storage.Thread) bool {
	return t.TurnOwner != nil && *t.TurnOwner == s.boot && s.hub.running(t.ID, *t.TurnID)
}

// stale reports whether a running reply has lost its process: this process
// owns it but no longer runs it, or another process owns it and it is older
// than any reply can run.
func (s *Service) stale(t storage.Thread, now time.Time) bool {
	if t.TurnOwner == nil {
		return true
	}
	if *t.TurnOwner == s.boot {
		return !s.hub.running(t.ID, *t.TurnID)
	}
	return t.TurnStartedAt == nil || now.Sub(*t.TurnStartedAt) > s.limits.StaleAfter
}

// admit takes a reply slot, or refuses with a BusyError. The WaitGroup is
// counted under the same lock that Stop closes, so Stop never waits on a
// reply admitted after it began.
func (s *Service) admit(orgID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return &BusyError{RetryAfter: 2 * time.Second}
	case s.running >= s.limits.Replies:
		return &BusyError{RetryAfter: 2 * time.Second}
	case s.perOrg[orgID] >= s.limits.RepliesPerOrg:
		return &BusyError{RetryAfter: 2 * time.Second, PerOrg: true}
	}
	s.running++
	s.perOrg[orgID]++
	s.turns.Add(1)
	return nil
}

func (s *Service) release(orgID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running--
	if s.perOrg[orgID]--; s.perOrg[orgID] <= 0 {
		delete(s.perOrg, orgID)
	}
	s.turns.Done()
}

// Start runs the narrator and the hub's janitor. Call it once the process
// serves the API.
func (s *Service) Start() {
	s.startOnce.Do(func() {
		if s.deps.Relay != nil {
			s.relayCancel = s.deps.Relay.Subscribe(s.receiveRelay)
			s.bg.Add(1)
			go func() {
				defer s.bg.Done()
				s.runRelay(s.bgStop)
			}()
		}
		s.bg.Add(2)
		go func() {
			defer s.bg.Done()
			s.janitor()
		}()
		go func() {
			defer s.bg.Done()
			if s.deps.Model == nil {
				<-s.bgStop
				return
			}
			newNarrator(s).run(s.bgStop)
		}()
	})
}

func (s *Service) janitor() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.bgStop:
			return
		case <-ticker.C:
			s.hub.sweep()
		}
	}
}

// CloseStreams ends every open thread stream, so a graceful HTTP drain is not
// held open by connected readers. Replies keep running until Stop.
func (s *Service) CloseStreams() {
	s.streamsOnce.Do(func() {
		close(s.streamsDone)
		s.hub.closeAll()
	})
}

// Stop refuses new replies, cancels the running ones, and records them as
// interrupted in one write, so a person who returns sees a reply they can
// retry rather than one that never ends. It waits for the background loops
// and replies up to ctx's deadline.
func (s *Service) Stop(ctx context.Context) {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.startOnce.Do(func() {})
	s.stopOnce.Do(func() {
		close(s.bgStop)
		if s.relayCancel != nil {
			s.relayCancel()
		}
	})
	s.cancel()

	done := make(chan struct{})
	go func() {
		s.turns.Wait()
		s.bg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		s.log.Warn("threads: stop deadline passed with replies still running")
	}
	// After the replies, so a reader still attached hears each one end.
	s.CloseStreams()
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	n, err := s.deps.Store.InterruptThreadTurns(write, s.boot, codeInterrupted)
	if err != nil {
		s.log.Error("threads: record interrupted replies", "error", err)
		return
	}
	if n > 0 {
		s.log.Info("threads: interrupted replies", "count", n)
	}
}

// threadTitle names a new thread after its first message until the model
// titles the draft.
func threadTitle(message string) string {
	title := []rune(strings.Join(strings.Fields(message), " "))
	if len(title) > 60 {
		return string(title[:60]) + "…"
	}
	return string(title)
}

// UseGate stops narration once a newer version is active; replies already
// running finish. Nil is always open.
func (s *Service) UseGate(g *workgate.Gate) { s.gate = g }
