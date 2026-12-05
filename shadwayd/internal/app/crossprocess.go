package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// How the two halves of a split deployment reach each other. An API-only
// process has no DBOS runtime, so everything it would have handed the worker
// in-process becomes a durable record plus a NOTIFY:
//
//   - starting a run: the committed created task is the record (the worker's
//     reconciler already re-submits those); the NOTIFY only makes it immediate.
//   - waking a run (a human decision, a routed webhook): a workflow_wakes row
//     the worker delivers with the original idempotency key.
//   - kicking the operation runners after an answered need: a NOTIFY in front
//     of the runners' own periodic sweeps.
//
// A process that runs the worker keeps the direct in-process calls, so the
// default both mode behaves exactly as before.
const (
	// controlSweepInterval paces the worker's backstop pass over due wakes, for
	// a notification lost while its listener reconnected.
	controlSweepInterval = 5 * time.Second
	// wakeDeliveryBatch bounds one delivery pass; a full batch loops at once.
	wakeDeliveryBatch = 64
	// outboxWriteTimeout bounds an outbox write made on a caller's behalf when
	// the calling port carries no context (the ingress waker).
	outboxWriteTimeout = 10 * time.Second
	// maxMissingWorkflowAttempts is how many times a wake for a workflow DBOS
	// does not know is retried (about 25 minutes of backoff) before it is
	// dropped. A webhook can race its run's start by seconds; a workflow still
	// missing after that never existed, and nothing is left to wake. Every
	// other failure (the DBOS database unreachable, say) retries indefinitely,
	// so an outage never drops a decision.
	maxMissingWorkflowAttempts = 12
)

// wakeOutbox is the API-only process's side: the Starter, ApprovalWaker and
// ingress Waker ports, backed by the application database.
type wakeOutbox struct {
	store *storage.Store
	log   *slog.Logger
}

var (
	_ service.Starter       = (*wakeOutbox)(nil)
	_ service.ApprovalWaker = (*wakeOutbox)(nil)
)

func newWakeOutbox(store *storage.Store, logger *slog.Logger) *wakeOutbox {
	return &wakeOutbox{store: store, log: logger}
}

// Start asks the workers to start taskID now. The created task row, committed
// before Start is called, is what guarantees the start; a failed NOTIFY only
// leaves it to the reconciler's next sweep, so it is logged, not returned.
func (o *wakeOutbox) Start(ctx context.Context, taskID string) error {
	if err := o.store.Notify(ctx, storage.ChannelMandateStartRequested, taskID); err != nil {
		o.log.Warn("app: notify workers of a run to start; the reconciler will start it", "task_id", taskID, "error", err)
	}
	return nil
}

// WakeApproval records the decision for a worker to deliver. It keeps the
// port's contract: the same idempotency key is one message, first payload wins.
func (o *wakeOutbox) WakeApproval(ctx context.Context, workflowID, topic string, signal agent.Signal, idempotencyKey string) error {
	return o.enqueue(ctx, workflowID, topic, signal, idempotencyKey)
}

// IngressWaker is the ingress router's Waker over the outbox. The provider
// event identity is the idempotency key, so a redelivered webhook is one wake.
func (o *wakeOutbox) IngressWaker() ingress.Waker {
	return ingress.WakerFunc(func(taskID, topic, messageID string, sig agent.Signal) error {
		ctx, cancel := context.WithTimeout(context.Background(), outboxWriteTimeout)
		defer cancel()
		return o.enqueue(ctx, taskID, topic, sig, messageID)
	})
}

// kick asks workers to run one operation dispatch pass now.
func (o *wakeOutbox) kick(what string) {
	ctx, cancel := context.WithTimeout(context.Background(), outboxWriteTimeout)
	defer cancel()
	if err := o.store.Notify(ctx, storage.ChannelOperationKick, what); err != nil {
		o.log.Warn("app: kick workers; their sweep will pick the work up", "kick", what, "error", err)
	}
}

func (o *wakeOutbox) enqueue(ctx context.Context, workflowID, topic string, signal agent.Signal, key string) error {
	if key == "" {
		// Without a key every call is its own message, as scheduler.Wake treats
		// a keyless send; a fresh key keeps that meaning through the outbox.
		key = ids.New("wak")
	}
	payload, err := json.Marshal(signal)
	if err != nil {
		return fmt.Errorf("app: encode wake for %s: %w", workflowID, err)
	}
	return o.store.EnqueueWorkflowWake(ctx, storage.WorkflowWake{
		WorkflowID: workflowID, Topic: topic, IdempotencyKey: key, Payload: payload,
	})
}

// controlPlane is the worker's side: it delivers outbox wakes through the
// in-process DBOS runtime and turns start and kick notifications into
// immediate passes of the reconciler and the operation runners.
type controlPlane struct {
	store *storage.Store
	log   *slog.Logger
	// wake is the worker's DBOS send with idempotency.
	wake func(ctx context.Context, workflowID, topic string, sig agent.Signal, key string) error
	// startRuns, kickCommands and kickInvocations run a pass now; each is
	// optional and must not block.
	startRuns       func()
	kickCommands    func()
	kickInvocations func()
	// sweepOperations and deliverOperationWakes run an operation runner's
	// lease sweep or wake delivery now; optional, must not block.
	sweepOperations       func()
	deliverOperationWakes func()
	// drainIngress runs an ingress inbox pass now; optional, must not block.
	drainIngress func()

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	// listening closes once the listener is subscribed (or failed to be), so
	// a caller can know a notification sent from then on will be heard.
	listening chan struct{}
}

func newControlPlane(store *storage.Store, logger *slog.Logger, wake func(context.Context, string, string, agent.Signal, string) error) *controlPlane {
	return &controlPlane{
		store: store, log: logger, wake: wake,
		stop: make(chan struct{}), done: make(chan struct{}), listening: make(chan struct{}),
	}
}

// Start begins listening and sweeping. Call once, after the DBOS runtime is
// launched, since delivering a wake needs it.
func (c *controlPlane) Start() { go c.run() }

// Stop ends the loop and waits for it.
func (c *controlPlane) Stop() {
	c.stopOnce.Do(func() { close(c.stop) })
	<-c.done
}

func (c *controlPlane) run() {
	defer close(c.done)
	listener, err := c.store.Listen(context.Background(), c.log,
		storage.ChannelWorkflowWakeRequested, storage.ChannelMandateStartRequested, storage.ChannelOperationKick,
		storage.ChannelIngressInboxReady)
	if err != nil {
		// The records are still swept; only latency suffers.
		c.log.Warn("app: control listener unavailable; split-mode wakes fall back to the sweep", "error", err)
	}
	close(c.listening)
	var notes <-chan storage.Notification
	if listener != nil {
		notes = listener.Notifications()
		defer listener.Close()
	}
	ticker := time.NewTicker(controlSweepInterval)
	defer ticker.Stop()

	c.deliverWakes()
	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
			c.deliverWakes()
		case n, ok := <-notes:
			if !ok {
				notes = nil
				continue
			}
			c.handle(n)
		}
	}
}

func (c *controlPlane) handle(n storage.Notification) {
	switch n.Channel {
	case storage.ChannelWorkflowWakeRequested:
		c.deliverWakes()
	case storage.ChannelMandateStartRequested:
		call(c.startRuns)
	case storage.ChannelIngressInboxReady:
		call(c.drainIngress)
	case storage.ChannelOperationKick:
		switch n.Payload {
		case storage.OperationKickCommands:
			call(c.kickCommands)
		case storage.OperationKickInvocations:
			call(c.kickInvocations)
		case storage.OperationKickSweep:
			call(c.sweepOperations)
		case storage.OperationKickWakes:
			call(c.deliverOperationWakes)
		}
	case storage.ListenerResubscribed:
		// Anything sent while the listener was down is gone; catch up on all of it.
		c.deliverWakes()
		call(c.startRuns)
		call(c.kickCommands)
		call(c.kickInvocations)
		call(c.sweepOperations)
		call(c.deliverOperationWakes)
		call(c.drainIngress)
	}
}

// deliverWakes drains every due wake, a batch at a time.
func (c *controlPlane) deliverWakes() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), controlSweepInterval)
		_, more, err := c.store.DeliverWorkflowWakes(ctx, time.Now().UTC(), wakeDeliveryBatch, c.deliver)
		cancel()
		if err != nil {
			c.log.Warn("app: deliver workflow wakes", "error", err)
			return
		}
		if !more {
			return
		}
	}
}

func (c *controlPlane) deliver(ctx context.Context, w storage.WorkflowWake) error {
	var sig agent.Signal
	if err := json.Unmarshal(w.Payload, &sig); err != nil {
		return fmt.Errorf("app: decode wake for %s: %w", w.WorkflowID, err)
	}
	if err := c.wake(ctx, w.WorkflowID, w.Topic, sig, w.IdempotencyKey); err != nil {
		if errors.Is(err, dbos.ErrNonExistentWorkflow) && w.Attempts+1 >= maxMissingWorkflowAttempts {
			c.log.Warn("app: dropping a wake for a workflow that does not exist",
				"workflow_id", w.WorkflowID, "topic", w.Topic, "attempts", w.Attempts+1)
			return nil
		}
		if w.Attempts >= 5 {
			c.log.Warn("app: workflow wake keeps failing", "workflow_id", w.WorkflowID, "attempts", w.Attempts+1, "error", err)
		}
		return err
	}
	return nil
}

func call(f func()) {
	if f != nil {
		f()
	}
}
