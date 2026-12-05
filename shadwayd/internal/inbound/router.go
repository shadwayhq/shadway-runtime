// Package inbound routes messages people send to a workspace. The webhook edge
// only records a message and queues it; this package decides, afterwards, who
// handles it. The order is fixed:
//
//  1. Consent keywords (STOP, START, HELP) update the conversation and stop
//     there, before any agent can see them.
//  2. A running job linked to the conversation receives the message.
//  3. Later steps, in the order the composition root supplies them: reopen a
//     recent job, a standing order, intake under the number's agent, or a
//     notification to a person.
//
// Routing reads job status itself rather than trusting the ingress pipeline to
// notice a finished task: ingress wakes whatever task id it is given, and a
// finished task never reads the signal.
package inbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/smsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

const (
	// Provider and Capability name inbound SMS in the ingress pipeline. No
	// webhook translator emits them: only this router does, so a correlation
	// key it builds is never attacker-supplied.
	Provider   = "sms"
	Capability = "sms"
	// KindReceived is the event kind a job sees when a text reaches it.
	KindReceived = "sms.received"

	maxConcurrent = 4
	// maxAttempts bounds retries of an infrastructure failure. A message that
	// exhausts them is marked failed and stays visible in its thread.
	maxAttempts   = 8
	baseBackoff   = 5 * time.Second
	maxBackoff    = 10 * time.Minute
	leaseDuration = 2 * time.Minute
)

// Dispositions record what routing decided for a message.
const (
	DispositionConsent   = "consent"
	DispositionDelivered = "delivered"
	// DispositionUnhandled means no step took the message. It stays in the
	// conversation, where the contact page shows it.
	DispositionUnhandled = "unhandled"
)

// Store is the storage the router reads and writes.
type Store interface {
	ClaimInboundMessage(ctx context.Context, token string, now, leaseUntil time.Time) (storage.ConversationMessage, error)
	SettleInboundMessage(ctx context.Context, id, token string, out storage.InboundOutcome, now time.Time) error
	GetConversationByID(ctx context.Context, id string) (storage.Conversation, error)
	ConversationIdentity(ctx context.Context, c storage.Conversation) (storage.ContactIdentity, error)
	ListConversationJobs(ctx context.Context, conversationID string) ([]storage.ConversationJob, error)
	LinkConversationJob(ctx context.Context, c storage.Conversation, mandateID, role string, at time.Time) error
	SetConversationConsent(ctx context.Context, id, consent string, at time.Time) error
	LatestMandateRun(ctx context.Context, mandateID string) (storage.MandateRun, error)
}

// Deliverer hands an event to the ingress pipeline, which records it on the
// job's stream and wakes the task. *ingress.Router satisfies it.
type Deliverer interface {
	Route(ctx context.Context, raw ingress.RawEvent) (ingress.Disposition, error)
}

// Message is everything a routing step knows about one inbound text.
type Message struct {
	Conversation storage.Conversation
	Identity     storage.ContactIdentity
	Message      storage.ConversationMessage
	// Jobs are the jobs linked to the conversation, most recently active
	// first.
	Jobs []storage.ConversationJob
}

// Outcome is what a step did with a message it handled.
type Outcome struct {
	Disposition string
	MandateID   string
	// Deliver asks the router to hand the message to MandateID's latest run,
	// for a step that found or made a job (a new intake job).
	Deliver bool
	// Settled means the step already settled the message in its own
	// transaction (a reopen does), so the router must not settle it again.
	Settled bool
}

// Step is one routing stage after active-job delivery. It returns handled
// false to pass the message to the next step. An error is retried.
type Step interface {
	Handle(ctx context.Context, m Message) (out Outcome, handled bool, err error)
}

// Config wires a Router. Steps run in order after active-job delivery.
type Config struct {
	Store     Store
	Deliverer Deliverer
	Steps     []Step
	// Media downloads MMS attachments for the job a text reaches. Nil
	// leaves attachments as vendor URLs in the conversation.
	Media  MediaFetcher
	Clock  shadway.Clock
	Logger *slog.Logger
}

// Router drains the inbound routing queue in the background.
type Router struct {
	gate   *workgate.Gate
	cfg    Config
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// New returns a stopped router; call Start to run it.
func New(cfg Config) (*Router, error) {
	if cfg.Store == nil || cfg.Deliverer == nil || cfg.Clock == nil || cfg.Logger == nil {
		return nil, errors.New("inbound: store, deliverer, clock, and logger are required")
	}
	return &Router{cfg: cfg, done: make(chan struct{})}, nil
}

// Start runs the routing loop until Stop. It is safe to call more than once.
func (r *Router) Start() {
	r.once.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		r.cancel = cancel
		go r.loop(ctx)
	})
}

// Stop cancels the loop and waits for in-flight routes to finish.
func (r *Router) Stop() {
	if r.cancel == nil {
		return
	}
	r.cancel()
	<-r.done
}

func (r *Router) loop(ctx context.Context) {
	defer close(r.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for len(sem) < cap(sem) {
				msg, token, ok := r.claim(ctx)
				if !ok {
					break
				}
				sem <- struct{}{}
				wg.Add(1)
				go func() {
					defer func() { <-sem; wg.Done() }()
					r.routeAndSettle(ctx, msg, token)
				}()
			}
		}
	}
}

// Drain routes due messages one at a time until none are left. Tests use it
// to run the router deterministically.
func (r *Router) Drain(ctx context.Context) {
	for {
		msg, token, ok := r.claim(ctx)
		if !ok {
			return
		}
		r.routeAndSettle(ctx, msg, token)
	}
}

func (r *Router) claim(ctx context.Context) (storage.ConversationMessage, string, bool) {
	if !r.gate.Open() {
		return storage.ConversationMessage{}, "", false
	}
	now := r.cfg.Clock.Now().UTC()
	token := ids.New("rtl")
	msg, err := r.cfg.Store.ClaimInboundMessage(ctx, token, now, now.Add(leaseDuration))
	if errors.Is(err, storage.ErrNotFound) {
		return storage.ConversationMessage{}, "", false
	}
	if err != nil {
		if ctx.Err() == nil {
			r.cfg.Logger.Warn("inbound: claim message", "err", err)
		}
		return storage.ConversationMessage{}, "", false
	}
	return msg, token, true
}

func (r *Router) routeAndSettle(ctx context.Context, msg storage.ConversationMessage, token string) {
	out, err := r.route(ctx, msg)
	if err == nil && out.Settled {
		return
	}
	now := r.cfg.Clock.Now().UTC()
	settle := storage.InboundOutcome{Status: storage.RouteRouted, Disposition: out.Disposition, MandateID: out.MandateID}
	if err != nil {
		settle = retryOutcome(msg.Attempts, err, now)
		r.cfg.Logger.Warn("inbound: route message", "message", msg.ID, "attempt", msg.Attempts, "err", err)
	}
	if err := r.cfg.Store.SettleInboundMessage(ctx, msg.ID, token, settle, now); err != nil {
		// The lease expires and another attempt re-routes the message.
		// Delivery is idempotent on the vendor message id, so that attempt
		// cannot wake the job twice.
		r.cfg.Logger.Warn("inbound: settle message", "message", msg.ID, "err", err)
	}
}

func retryOutcome(attempts int, err error, now time.Time) storage.InboundOutcome {
	if attempts >= maxAttempts {
		return storage.InboundOutcome{Status: storage.RouteFailed, LastError: err.Error()}
	}
	backoff := baseBackoff << min(attempts, 16)
	if backoff > maxBackoff {
		backoff = maxBackoff
	}
	next := now.Add(backoff)
	return storage.InboundOutcome{Status: storage.RoutePending, LastError: err.Error(), NextAttemptAt: &next}
}

// route decides one message's handler and hands it over.
func (r *Router) route(ctx context.Context, msg storage.ConversationMessage) (Outcome, error) {
	conv, err := r.cfg.Store.GetConversationByID(ctx, msg.ConversationID)
	if err != nil {
		return Outcome{}, err
	}
	if msg.Keyword != "" {
		return r.applyConsent(ctx, conv, msg)
	}
	identity, err := r.cfg.Store.ConversationIdentity(ctx, conv)
	if err != nil {
		return Outcome{}, err
	}
	jobs, err := r.cfg.Store.ListConversationJobs(ctx, conv.ID)
	if err != nil {
		return Outcome{}, err
	}
	m := Message{Conversation: conv, Identity: identity, Message: msg, Jobs: jobs}
	if job, ok := activeJob(jobs); ok {
		return r.deliver(ctx, m, job.MandateID)
	}
	for _, step := range r.cfg.Steps {
		out, handled, err := step.Handle(ctx, m)
		if err != nil {
			return Outcome{}, err
		}
		if !handled {
			continue
		}
		if !out.Deliver {
			return out, nil
		}
		delivered, err := r.deliver(ctx, m, out.MandateID)
		if err != nil {
			return Outcome{}, err
		}
		delivered.Disposition = out.Disposition
		return delivered, nil
	}
	return Outcome{Disposition: DispositionUnhandled}, nil
}

// applyConsent records a carrier keyword. Telnyx already sent the required
// auto-reply, so nothing else happens: an agent woken by "STOP" could answer
// someone who just opted out.
func (r *Router) applyConsent(ctx context.Context, conv storage.Conversation, msg storage.ConversationMessage) (Outcome, error) {
	var consent string
	switch msg.Keyword {
	case "stop":
		consent = storage.ConsentOptedOut
	case "start":
		consent = storage.ConsentOptedIn
	default:
		return Outcome{Disposition: DispositionConsent}, nil
	}
	if err := r.cfg.Store.SetConversationConsent(ctx, conv.ID, consent, msg.OccurredAt); err != nil {
		return Outcome{}, err
	}
	return Outcome{Disposition: DispositionConsent}, nil
}

// deliver hands a message to a job's latest run through the ingress pipeline
// and records the job's activity on the conversation.
func (r *Router) deliver(ctx context.Context, m Message, mandateID string) (Outcome, error) {
	run, err := r.cfg.Store.LatestMandateRun(ctx, mandateID)
	if err != nil {
		return Outcome{}, fmt.Errorf("inbound: latest run of %s: %w", mandateID, err)
	}
	raw := receivedEvent(m, run.TaskID)
	raw.Artifacts = mediaArtifacts(ctx, r.cfg.Media, m.Message, r.cfg.Clock.Now().UTC(), r.cfg.Logger)
	if _, err := r.cfg.Deliverer.Route(ctx, raw); err != nil {
		return Outcome{}, fmt.Errorf("inbound: deliver to %s: %w", mandateID, err)
	}
	if err := r.cfg.Store.LinkConversationJob(ctx, m.Conversation, mandateID, "participant", m.Message.OccurredAt); err != nil {
		return Outcome{}, err
	}
	return Outcome{Disposition: DispositionDelivered, MandateID: mandateID}, nil
}

// receivedEvent shapes the event a job sees. The body is sender-controlled
// text; sender_verified tells the planner whether the sender proved who they
// are, which gates anything touching payment, identity, or bank details.
func receivedEvent(m Message, taskID string) ingress.RawEvent {
	msg := m.Message
	return ingress.RawEvent{
		Provider: Provider, ProviderEventID: msg.ProviderMessageID,
		Capability: Capability, Kind: KindReceived,
		CorrelationKeys: []string{"task:" + taskID},
		Payload: map[string]any{
			"conversation_id":         m.Conversation.ID,
			"contact_id":              m.Conversation.ContactID,
			"message_id":              msg.ProviderMessageID,
			"conversation_message_id": msg.ID,
			"from":                    m.Conversation.ContactAddress,
			"to":                      m.Conversation.WorkspaceAddress,
			"body":                    msg.Body,
			"body_withheld":           msg.BodyWithheld,
			"media_count":             mediaCount(msg),
			"sender_verified":         m.Identity.Verified(),
			"received_at":             msg.OccurredAt.UTC().Format(time.RFC3339),
		},
		Proof:      "sms://message/" + msg.ProviderMessageID,
		ReceivedAt: msg.OccurredAt,
	}
}

// externalEvent is the recorded form of a received text: what a job's
// timeline shows and, as a signal, what a job opened for the text starts on.
func externalEvent(m Message, taskID string) shadway.ExternalEvent {
	raw := receivedEvent(m, taskID)
	return shadway.ExternalEvent{
		Provider: raw.Provider, ProviderEventID: raw.ProviderEventID,
		Capability: raw.Capability, Kind: raw.Kind, TaskID: taskID,
		CorrelationKey: "conversation:" + m.Conversation.ID,
		Payload:        raw.Payload, Proof: raw.Proof, ReceivedAt: raw.ReceivedAt,
	}
}

// KindHandoff is the event a job sees when an intake job attaches a
// conversation to it.
const KindHandoff = "sms.handoff"

// ingressHandoff shapes the event that tells a running job a conversation
// was handed to it. The note is the intake job's summary; the contact's own
// words stay in the conversation, where sms.read_conversation labels them.
func ingressHandoff(conv storage.Conversation, taskID string, r smsbind.AttachRequest) ingress.RawEvent {
	return ingress.RawEvent{
		Provider: Provider, ProviderEventID: r.Origin,
		Capability: Capability, Kind: KindHandoff,
		CorrelationKeys: []string{"task:" + taskID},
		Payload: map[string]any{
			"conversation_id": conv.ID,
			"contact_id":      conv.ContactID,
			"from":            conv.ContactAddress,
			"to":              conv.WorkspaceAddress,
			"note":            r.Note,
			"handed_off_by":   r.IntakeMandateID,
		},
		Proof: "sms://conversation/" + conv.ID,
	}
}

// mediaCount is how many attachments a message carried.
func mediaCount(msg storage.ConversationMessage) int {
	var media []json.RawMessage
	if json.Unmarshal(msg.Media, &media) != nil {
		return 0
	}
	return len(media)
}

// activeJob returns the most recently active job that has not finished.
func activeJob(jobs []storage.ConversationJob) (storage.ConversationJob, bool) {
	for _, j := range jobs {
		if !ontology.IsTerminal(gen.MandateStatus(j.Status)) {
			return j, true
		}
	}
	return storage.ConversationJob{}, false
}

// UseGate stops the router claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (r *Router) UseGate(g *workgate.Gate) { r.gate = g }
