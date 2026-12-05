package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// Admission NOTIFY channels. These names are a contract with the database triggers
// in the admission migration: a trigger sends on exactly these channels, and the
// listener subscribes to exactly these, so a change here is a change there.
const (
	// ChannelCapacityChanged fires when a capacity slot frees, carrying the
	// "rule_id|scope_kind|scope_id" of the pool that changed so the waker can look
	// up only the operations parked on it.
	ChannelCapacityChanged = "admission_capacity_changed"

	// ChannelPolicyChanged fires when an org and mode's current policy revision
	// advances, carrying "org_id|mode" so a cache holder can drop just that entry.
	ChannelPolicyChanged = "admission_policy_changed"
)

// Stream NOTIFY channels, sent by the triggers in the stream_notify migration.
// Like the admission channels they are a contract with those triggers.
const (
	// ChannelEventAppended fires once per committed event insert (collapsed
	// per transaction), carrying "org_id|mode|mandate_id".
	ChannelEventAppended = "event_appended"

	// ChannelThreadChanged fires when a thread's version advances, carrying the
	// thread id.
	ChannelThreadChanged = "thread_changed"

	// ChannelThreadEvent carries one reply stream event (text, status, reset,
	// done, error) from the process running a thread's reply to every other API
	// process, as JSON. Sent by the thread service, not a trigger.
	ChannelThreadEvent = "thread_event"

	// ChannelCallChanged fires when a call's record, transcript or notes
	// change, carrying "org_id|mode|call_id". Sent by the store, not a trigger.
	ChannelCallChanged = "call_changed"

	// ChannelBrowserRunChanged fires when anything a browser run's stream
	// shows changes (the run, its steps, its frames), carrying
	// "org_id|mode|run_id". Sent by triggers (0179).
	ChannelBrowserRunChanged = "browser_run_changed"
)

// Control NOTIFY channels between an API-only process and the workers. Each is
// a fast signal in front of a durable record a worker also sweeps, so a lost
// notification delays work to the next sweep and never loses it.
const (
	// ChannelWorkflowWakeRequested fires when a workflow_wakes row is inserted.
	ChannelWorkflowWakeRequested = "workflow_wake_requested"

	// ChannelMandateStartRequested fires when an API-only process created a run
	// that a worker must start. The payload is the task id; the created task row
	// is the record.
	ChannelMandateStartRequested = "mandate_start_requested"

	// ChannelIngressInboxReady fires when verified webhook deliveries are
	// inserted into ingress_inbox (once per inserting statement).
	ChannelIngressInboxReady = "ingress_inbox_ready"

	// ChannelOperationKick asks workers to run a dispatch pass now instead of at
	// their next sweep. The payload names it: OperationKickCommands or
	// OperationKickInvocations.
	ChannelOperationKick = "operation_kick"
)

// Operation kick payloads on ChannelOperationKick.
const (
	OperationKickCommands    = "commands"
	OperationKickInvocations = "invocations"
	// OperationKickSweep and OperationKickWakes are sent by triggers (migration
	// 0184): a loop operation became leasable, or a parent wake was written.
	OperationKickSweep = "sweep"
	OperationKickWakes = "wakes"
)

// ListenerResubscribed is the Channel of a synthetic Notification the listener
// emits after it reconnects and re-issues every LISTEN. Anything sent while the
// connection was down is lost, so a consumer that tracks state from
// notifications treats this as "something may have changed everywhere". It is
// not a legal unquoted Postgres identifier, so no real channel can collide with
// it.
const ListenerResubscribed = "shadwayd.listener.resubscribed"

// Notification is one delivered Postgres NOTIFY: the channel it arrived on and the
// notifying statement's payload, empty when it sent none.
type Notification struct {
	Channel string
	Payload string
}

// Listener holds a dedicated connection, outside the pool, on which it LISTENs to a
// set of channels and forwards each notification to its Notifications channel. It
// reconnects on its own when the connection drops, re-issuing every LISTEN, since a
// dropped connection silently loses the subscription. Notifications are a fast
// signal, never the authority: every parked operation also carries a durable
// retry_at timeout, so a notification missed during a reconnect window only delays a
// wake to that timeout, it never loses one.
type Listener struct {
	dsn      string
	channels []string
	log      *slog.Logger

	out    chan Notification
	cancel context.CancelFunc
	done   chan struct{}
}

// Listen opens the listener and starts its receive loop, returning once the first
// connection is subscribed so a caller that immediately triggers a NOTIFY does not
// race the subscription. The caller owns the returned Listener and must Close it.
func (s *Store) Listen(ctx context.Context, log *slog.Logger, channels ...string) (*Listener, error) {
	if len(channels) == 0 {
		return nil, errors.New("storage: Listen needs at least one channel")
	}
	conn, err := s.dialAndSubscribe(ctx, channels)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	l := &Listener{
		dsn:      s.dsn,
		channels: channels,
		log:      log,
		// Buffered so a burst of notifications does not block the receive loop between
		// the consumer's reads; the consumer coalesces by scope anyway.
		out:    make(chan Notification, 64),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go l.run(runCtx, conn)
	return l, nil
}

// Notifications is the stream of delivered notifications. It is closed when the
// listener stops.
func (l *Listener) Notifications() <-chan Notification { return l.out }

// Close stops the receive loop, closes the connection, and closes Notifications.
// It is safe to call once.
func (l *Listener) Close() {
	l.cancel()
	<-l.done
}

// run forwards notifications until the context is cancelled, reconnecting with a
// bounded backoff whenever the connection fails.
func (l *Listener) run(ctx context.Context, conn *pgx.Conn) {
	defer close(l.done)
	defer close(l.out)

	backoff := 100 * time.Millisecond
	const maxBackoff = 5 * time.Second
	for {
		if conn == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			var err error
			conn, err = dialAndSubscribe(ctx, l.dsn, l.channels)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				l.log.Warn("admission listener reconnect", "err", err)
				backoff = min(backoff*2, maxBackoff)
				continue
			}
			backoff = 100 * time.Millisecond
			select {
			case l.out <- Notification{Channel: ListenerResubscribed}:
			case <-ctx.Done():
				_ = conn.Close(context.Background())
				return
			}
		}

		note, err := conn.WaitForNotification(ctx)
		if err != nil {
			_ = conn.Close(context.Background())
			conn = nil
			if ctx.Err() != nil {
				return
			}
			continue
		}
		select {
		case l.out <- Notification{Channel: note.Channel, Payload: note.Payload}:
		case <-ctx.Done():
			_ = conn.Close(context.Background())
			return
		}
	}
}

// dialAndSubscribe opens a fresh connection and issues LISTEN for each channel.
func (s *Store) dialAndSubscribe(ctx context.Context, channels []string) (*pgx.Conn, error) {
	return dialAndSubscribe(ctx, s.dsn, channels)
}

func dialAndSubscribe(ctx context.Context, dsn string, channels []string) (*pgx.Conn, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: listener connect: %w", err)
	}
	for _, ch := range channels {
		// The channel names are internal constants, never user input, so the identifier
		// interpolation carries no injection surface. pgx has no placeholder form for a
		// LISTEN channel.
		if _, err := conn.Exec(ctx, "listen "+ch); err != nil {
			_ = conn.Close(context.Background())
			return nil, fmt.Errorf("storage: listen %s: %w", ch, err)
		}
	}
	return conn, nil
}
