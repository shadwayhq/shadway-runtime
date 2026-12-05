// Package ingress turns the outside world's webhooks into task wake-ups: the
// missing half of waiting. The agent loop can park on [agent.DirectiveAwait]
// and the scheduler can deliver a durable message — this package is the
// pipeline between them, so "the supplier replied" becomes a recorded
// [shadway.ExternalEvent] and a signal on exactly the right task's topic.
//
// The SDK owns the pipeline, not the lookup. Which provider-side identifier
// (thread ID, call ID, run ID) belongs to which task is application state,
// written by the app when a task initiates an outbound interaction ("I sent
// email in thread T for task X"); the [Correlator] port is where the app
// answers that question. Everything around it — validation, duplicate
// suppression, recording, waking — is deterministic pipeline the SDK provides
// once, instead of every application hand-wiring it per webhook.
//
// # Delivery semantics
//
// Webhook providers deliver at-least-once, so [Router.Route] processes each
// (provider, provider event ID) under a durable lease: Claim elects one active
// delivery, Complete marks it done only after recording and waking succeed, and
// Release makes ordinary failures immediately retryable. A process crash cannot
// strand an event forever because Dedupe implementations must let an expired
// lease be reclaimed. Recording and waking are themselves idempotent on the
// provider event identity, so a retry after either operation succeeded but its
// acknowledgement was lost remains safe.
//
// An event whose keys correlate to no task is recorded as an orphan
// ([DispositionOrphaned]) rather than dropped: "we could not place it" is an
// auditable fact, and the stored orphan is what lets an operator replay it
// once the missing correlation state is repaired.
package ingress

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"
)

// RawEvent is what a provider adapter hands the router: the occurrence in the
// SDK's vocabulary plus the provider-side identity the pipeline needs for
// dedupe and correlation. It is the pre-correlation twin of
// [shadway.ExternalEvent] — same occurrence, before the pipeline has decided
// which task it belongs to.
type RawEvent struct {
	// Provider identifies the adapter that produced this event ("gmail",
	// "telnyx") and namespaces ProviderEventID for dedupe. It is data supplied
	// by the application's composition root; the SDK compares it, never
	// interprets it.
	Provider string

	// ProviderEventID is the vendor's unique identifier for this delivery (a
	// webhook ID, a message ID). Together with Provider it is the dedupe key,
	// so it MUST be stable across the vendor's redeliveries of the same event.
	ProviderEventID string

	// Capability and Kind classify the occurrence — see the corresponding
	// [shadway.ExternalEvent] fields.
	Capability string
	Kind       string

	// CorrelationKeys are the provider-side identifiers that may tie this event
	// to a task (thread ID, call ID, To/From address, run ID), in decreasing
	// order of specificity. The [Correlator] resolves them; the first that
	// matches wins.
	CorrelationKeys []string

	// Payload, Proof, ReceivedAt carry through to the recorded event — see
	// [shadway.ExternalEvent]. ReceivedAt is captured by the caller (from an
	// injected [shadway.Clock] at the webhook edge), not read here: the router
	// is deliberately clock-free so its behavior is a pure function of its
	// inputs and ports.
	Payload    map[string]any
	Proof      string
	ReceivedAt time.Time

	// Artifacts carry through to the recorded event — see
	// [shadway.ExternalEvent.Artifacts].
	Artifacts []artifact.Pending
}

// Disposition is what became of one routed event — the closed set of pipeline
// outcomes, returned so the webhook edge can log and meter without parsing.
type Disposition string

const (
	// DispositionRouted: correlated, recorded, and the task's await topic woken.
	DispositionRouted Disposition = "routed"
	// DispositionDuplicate: this (provider, event ID) was already processed;
	// nothing was recorded and nothing woken.
	DispositionDuplicate Disposition = "duplicate"
	// DispositionOrphaned: no task claimed the correlation keys; the event was
	// recorded with an empty TaskID and nothing woken.
	DispositionOrphaned Disposition = "orphaned"
	// DispositionDelivered: the event was folded into an open durable operation.
	// The task's await topic was NOT woken directly; the operation's own wake
	// policy decides when the parent hears about it, so a mid-operation event does
	// not spuriously resume the planner.
	DispositionDelivered Disposition = "delivered"
)

// ErrEventInProgress means another delivery currently holds the event's live
// processing lease. Webhook edges should return a retryable response; once that
// lease completes the retry becomes a duplicate, and if its owner dies the
// expired lease becomes claimable.
var ErrEventInProgress = errors.New("ingress: event is already being processed")

// Correlator resolves a raw event's candidate keys to the task the event
// concerns. The application implements it over the correlation state it wrote
// when the task initiated the outbound interaction.
//
// Return ("", "", nil) when no task claims any key — a normal outcome (the
// router records an orphan), NOT an error. Return a non-nil error only for
// infrastructure failure (the lookup itself broke); the router propagates it
// so the webhook edge can signal the provider to retry.
type Correlator interface {
	Correlate(ctx context.Context, capability string, keys []string) (taskID, matchedKey string, err error)
}

// ClaimState is the result of trying to acquire an event's processing lease.
type ClaimState string

const (
	ClaimAcquired  ClaimState = "acquired"
	ClaimCompleted ClaimState = "completed"
	ClaimBusy      ClaimState = "busy"
)

// Claim is a durable inbox decision. Token MUST be non-empty for ClaimAcquired
// and empty for every other state: it is the lease holder's fencing capability
// for Complete and Release and must not be disclosed to competing deliveries.
type Claim struct {
	State ClaimState
	Token string
}

// Dedupe is the durable inbox state machine for at-least-once delivery.
// Implementations MUST use an atomic database operation and database time:
//
//   - a new, explicitly released, or expired event lease returns ClaimAcquired
//     with a fresh non-empty token;
//   - a live lease returns ClaimBusy with no token;
//   - a completed event returns ClaimCompleted forever with no token;
//   - Complete/Release affect the event only when token still owns its lease;
//     stale or invented tokens may return an error but MUST NOT mutate state.
//
// Leases MUST expire after a bounded deployment-chosen interval, so a process
// death between Claim and Release cannot permanently suppress provider retries.
type Dedupe interface {
	Claim(ctx context.Context, provider, eventID string) (Claim, error)
	Complete(ctx context.Context, provider, eventID, token string) error
	Release(ctx context.Context, provider, eventID, token string) error
}

// Recorder persists one resolved event durably — the app's event record, from
// which the ledger's audit story and (Phase 3) the context assembler read.
// Called for routed AND orphaned events; an orphan arrives with an empty
// TaskID.
type Recorder interface {
	// Record MUST be idempotent on (ev.Provider, ev.ProviderEventID). A retry may
	// repeat it after a successful write whose acknowledgement was lost. The
	// first payload is immutable; conflicting content may return an error but
	// MUST NOT overwrite it.
	Record(ctx context.Context, ev shadway.ExternalEvent) error
}

// Waker delivers the wake signal to a task's await topic. The application
// adapts its scheduler runtime, typically:
//
//	ingress.WakerFunc(func(taskID, topic, messageID string, sig agent.Signal) error {
//		return scheduler.Wake(rt, taskID, topic, sig, messageID)
//	})
//
// (An adapter func rather than the runtime itself because [scheduler.Wake] is
// generic over the payload type, which a method set cannot express.)
type Waker interface {
	// Wake MUST deliver at most once for (taskID, messageID). The scheduler.Wake
	// optional idempotency key implements this for DBOS. Reusing an identity with
	// conflicting signal content MUST preserve the first delivery.
	Wake(taskID, topic, messageID string, sig agent.Signal) error
}

// WakerFunc adapts a function to the [Waker] port.
type WakerFunc func(taskID, topic, messageID string, sig agent.Signal) error

// Wake implements [Waker].
func (f WakerFunc) Wake(taskID, topic, messageID string, sig agent.Signal) error {
	return f(taskID, topic, messageID, sig)
}

// OperationSink folds a correlated event into an open durable operation. It is
// the ingress hook for event-mode operation drivers (phone): an event that a
// running operation owns advances that operation instead of waking the task
// directly. The application implements it over its operation service.
//
// Return (true, nil) when an operation consumed the event: the router then does
// not wake the task, leaving the operation's own wake policy to decide. Return
// (false, nil) when no operation owns the event — the router falls back to the
// normal task wake. Return a non-nil error only for infrastructure failure, which
// the router propagates so the edge can signal a retry.
type OperationSink interface {
	Deliver(ctx context.Context, ev shadway.ExternalEvent) (handled bool, err error)
}

// Deps are the injected collaborators of a [Router]. Correlator, Dedupe,
// Recorder, and Waker are required; Operations is optional (nil disables
// operation delivery, and every correlated event takes the normal task wake).
type Deps struct {
	Correlator Correlator
	Dedupe     Dedupe
	Recorder   Recorder
	Waker      Waker
	Operations OperationSink
}

// Router is the ingress pipeline: dedupe, correlate, record, wake. Construct
// with [New]; safe for concurrent use if its ports are (it holds no state of
// its own).
type Router struct {
	deps Deps
}

// New validates the dependencies and returns a Router. Every port is required;
// a nil one is a composition-root bug and fails here, not on the first
// webhook.
func New(deps Deps) (*Router, error) {
	switch {
	case deps.Correlator == nil:
		return nil, fmt.Errorf("ingress: Correlator is required")
	case deps.Dedupe == nil:
		return nil, fmt.Errorf("ingress: Dedupe is required")
	case deps.Recorder == nil:
		return nil, fmt.Errorf("ingress: Recorder is required")
	case deps.Waker == nil:
		return nil, fmt.Errorf("ingress: Waker is required")
	}
	return &Router{deps: deps}, nil
}

// Route runs one raw event through the pipeline and reports its disposition.
//
// On error the caller should surface a retryable failure to the provider
// (HTTP 5xx). Once a claim is acquired, every ordinary failure releases it;
// after a process crash its lease expires. Repeating Record and Wake is safe by
// their idempotency contracts, so a redelivery always either finishes the event
// or observes it completed — it is never acknowledged merely because an
// earlier attempt started.
func (r *Router) Route(ctx context.Context, raw RawEvent) (Disposition, error) {
	if err := validate(raw); err != nil {
		return "", err
	}

	claim, err := r.deps.Dedupe.Claim(ctx, raw.Provider, raw.ProviderEventID)
	if err != nil {
		return "", fmt.Errorf("ingress: claim %s/%s: %w", raw.Provider, raw.ProviderEventID, err)
	}
	if claim.State != ClaimAcquired && claim.Token != "" {
		return "", fmt.Errorf("ingress: claim %s/%s returned a token for non-owner state %q", raw.Provider, raw.ProviderEventID, claim.State)
	}
	switch claim.State {
	case ClaimCompleted:
		return DispositionDuplicate, nil
	case ClaimBusy:
		return "", fmt.Errorf("%w: %s/%s", ErrEventInProgress, raw.Provider, raw.ProviderEventID)
	case ClaimAcquired:
		if claim.Token == "" {
			return "", fmt.Errorf("ingress: claim %s/%s returned an empty token", raw.Provider, raw.ProviderEventID)
		}
	default:
		return "", fmt.Errorf("ingress: claim %s/%s returned invalid state %q", raw.Provider, raw.ProviderEventID, claim.State)
	}

	fail := func(stageErr error) error {
		releaseErr := r.deps.Dedupe.Release(ctx, raw.Provider, raw.ProviderEventID, claim.Token)
		if releaseErr != nil {
			return errors.Join(stageErr, fmt.Errorf("ingress: release %s/%s: %w", raw.Provider, raw.ProviderEventID, releaseErr))
		}
		return stageErr
	}

	taskID, matchedKey, err := r.deps.Correlator.Correlate(ctx, raw.Capability, raw.CorrelationKeys)
	if err != nil {
		return "", fail(fmt.Errorf("ingress: correlate %s/%s: %w", raw.Provider, raw.ProviderEventID, err))
	}

	ev := shadway.ExternalEvent{
		Provider:        raw.Provider,
		ProviderEventID: raw.ProviderEventID,
		Capability:      raw.Capability,
		Kind:            raw.Kind,
		TaskID:          taskID,
		CorrelationKey:  matchedKey,
		Payload:         raw.Payload,
		Proof:           raw.Proof,
		ReceivedAt:      raw.ReceivedAt,
		Artifacts:       raw.Artifacts,
	}
	if err := r.deps.Recorder.Record(ctx, ev); err != nil {
		return "", fail(fmt.Errorf("ingress: record %s/%s: %w", raw.Provider, raw.ProviderEventID, err))
	}
	if taskID == "" {
		if err := r.deps.Dedupe.Complete(ctx, raw.Provider, raw.ProviderEventID, claim.Token); err != nil {
			return "", fail(fmt.Errorf("ingress: complete %s/%s: %w", raw.Provider, raw.ProviderEventID, err))
		}
		return DispositionOrphaned, nil
	}

	// An event a running operation owns advances that operation, not the task: the
	// operation's own wake policy decides when the parent hears about it. Only when
	// no operation claims the event does the task's await topic wake directly.
	if r.deps.Operations != nil {
		handled, err := r.deps.Operations.Deliver(ctx, ev)
		if err != nil {
			return "", fail(fmt.Errorf("ingress: deliver to operation %s/%s: %w", raw.Provider, raw.ProviderEventID, err))
		}
		if handled {
			if err := r.deps.Dedupe.Complete(ctx, raw.Provider, raw.ProviderEventID, claim.Token); err != nil {
				return "", fail(fmt.Errorf("ingress: complete %s/%s: %w", raw.Provider, raw.ProviderEventID, err))
			}
			return DispositionDelivered, nil
		}
	}

	messageID := ingressMessageID(raw.Provider, raw.ProviderEventID)
	if err := r.deps.Waker.Wake(taskID, agent.AwaitTopic(taskID), messageID, agent.EventSignal(ev)); err != nil {
		return "", fail(fmt.Errorf("ingress: wake task %s: %w", taskID, err))
	}
	if err := r.deps.Dedupe.Complete(ctx, raw.Provider, raw.ProviderEventID, claim.Token); err != nil {
		return "", fail(fmt.Errorf("ingress: complete %s/%s: %w", raw.Provider, raw.ProviderEventID, err))
	}
	return DispositionRouted, nil
}

// ingressMessageID encodes the provider/event tuple without delimiter
// ambiguity. Provider length makes ("a", "b:c") distinct from ("a:b", "c").
func ingressMessageID(provider, eventID string) string {
	return fmt.Sprintf("ingress:%d:%s%s", len(provider), provider, eventID)
}

// validate rejects an event the pipeline cannot process safely. Each required
// field guards an invariant: Provider+ProviderEventID make dedupe possible at
// all, and Capability+Kind are what the recorded event and the woken planner
// are classified by.
func validate(raw RawEvent) error {
	switch {
	case raw.Provider == "":
		return fmt.Errorf("ingress: RawEvent.Provider is required")
	case raw.ProviderEventID == "":
		return fmt.Errorf("ingress: RawEvent.ProviderEventID is required (dedupe is impossible without it)")
	case raw.Capability == "":
		return fmt.Errorf("ingress: RawEvent.Capability is required")
	case raw.Kind == "":
		return fmt.Errorf("ingress: RawEvent.Kind is required")
	}
	return nil
}
