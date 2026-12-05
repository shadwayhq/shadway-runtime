package storage

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// discardLogger keeps the listener's own warnings out of test output.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// recv waits for one notification, failing if none arrives in time.
func recv(t *testing.T, ch <-chan Notification) Notification {
	t.Helper()
	select {
	case n := <-ch:
		return n
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a notification")
		return Notification{}
	}
}

// A freed capacity slot notifies exactly the pool that changed, so the waker can
// look up only the operations parked on it. An acquire (in_use rising) sends
// nothing, so an admitting effect wakes no one.
func TestListenerCapacityChanged(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	l, err := s.Listen(ctx, discardLogger(), ChannelCapacityChanged)
	if err != nil {
		t.Fatalf("open listener: %v", err)
	}
	defer l.Close()

	rule, kind, id := "rule_cap_notify", "org", "acme_notify"
	// Seed the row (an INSERT: the trigger is on UPDATE only, so this is silent).
	if _, err := s.pool.Exec(ctx,
		`insert into admission_capacity (rule_id, scope_kind, scope_id, in_use) values ($1,$2,$3,2)
		 on conflict (rule_id, scope_kind, scope_id) do update set in_use = 2`,
		rule, kind, id); err != nil {
		t.Fatalf("seed capacity: %v", err)
	}

	// Raise occupancy: no notification should fire.
	if _, err := s.pool.Exec(ctx,
		`update admission_capacity set in_use = 3 where rule_id=$1 and scope_kind=$2 and scope_id=$3`,
		rule, kind, id); err != nil {
		t.Fatalf("raise capacity: %v", err)
	}
	// Lower it: this is the freed-slot signal.
	if _, err := s.pool.Exec(ctx,
		`update admission_capacity set in_use = 2 where rule_id=$1 and scope_kind=$2 and scope_id=$3`,
		rule, kind, id); err != nil {
		t.Fatalf("lower capacity: %v", err)
	}

	n := recv(t, l.Notifications())
	if n.Channel != ChannelCapacityChanged {
		t.Fatalf("channel = %q, want %q", n.Channel, ChannelCapacityChanged)
	}
	want := rule + "|" + kind + "|" + id
	if n.Payload != want {
		// The raise must not have produced its own notification ahead of the lower.
		t.Fatalf("payload = %q, want %q (a raise wrongly notified?)", n.Payload, want)
	}
}

// Advancing an org and mode's current policy revision notifies with "org|mode", so
// a cache holder can drop just that entry.
func TestListenerPolicyChanged(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	l, err := s.Listen(ctx, discardLogger(), ChannelPolicyChanged)
	if err != nil {
		t.Fatalf("open listener: %v", err)
	}
	defer l.Close()

	org, mode := "org_notify", "live"
	// A policy revision must exist for the pointer's foreign key; insert one, then
	// point the current-policy row at it (the pointer table carries the trigger).
	if _, err := s.pool.Exec(ctx,
		`insert into admission_policy_revisions (policy_id, org_id, mode, epoch, document, canonical_hash, actor, reason)
		 values ('pol_notify', $1, $2, 1, '{}'::jsonb, 'hash_notify', 'test', 'seed')
		 on conflict do nothing`, org, mode); err != nil {
		t.Fatalf("seed revision: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into admission_policy_current (org_id, mode, epoch, policy_id) values ($1,$2,1,'pol_notify')
		 on conflict (org_id, mode) do update set epoch = excluded.epoch, policy_id = excluded.policy_id`,
		org, mode); err != nil {
		t.Fatalf("set current policy: %v", err)
	}

	n := recv(t, l.Notifications())
	if n.Channel != ChannelPolicyChanged {
		t.Fatalf("channel = %q, want %q", n.Channel, ChannelPolicyChanged)
	}
	if want := org + "|" + mode; n.Payload != want {
		t.Fatalf("payload = %q, want %q", n.Payload, want)
	}
}

// recvMatching waits for a notification on channel with payload, skipping
// others: the shared test database carries other packages' traffic too.
func recvMatching(t *testing.T, ch <-chan Notification, channel, payload string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case n := <-ch:
			if n.Channel == channel && n.Payload == payload {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s %q", channel, payload)
		}
	}
}

// An appended event notifies its org, mode and mandate at commit, which is
// what wakes that mandate's and that workspace's open streams.
func TestListenerEventAppended(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	l, err := s.Listen(ctx, discardLogger(), ChannelEventAppended)
	if err != nil {
		t.Fatalf("open listener: %v", err)
	}
	defer l.Close()

	orgID, mandateID := seedMandate(t, s)
	if err := s.AppendEvent(ctx, outbox.Event{
		OrgID: orgID, Mode: "test", MandateID: mandateID, Type: outbox.TypeMandateStatusChanged,
		Data: json.RawMessage(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: "notify-test:" + mandateID,
	}); err != nil {
		t.Fatalf("append event: %v", err)
	}
	recvMatching(t, l.Notifications(), ChannelEventAppended, orgID+"|test|"+mandateID)
}

// A dropped listener connection is followed, once it is back, by a synthetic
// resubscribed notification, so a consumer knows it may have missed something.
func TestListenerSignalsResubscribe(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	l, err := s.Listen(ctx, discardLogger(), ChannelThreadChanged)
	if err != nil {
		t.Fatalf("open listener: %v", err)
	}
	defer l.Close()
	if _, err := s.pool.Exec(ctx,
		`select pg_terminate_backend(pid) from pg_stat_activity
		 where query = 'listen `+ChannelThreadChanged+`' and pid <> pg_backend_pid()`); err != nil {
		t.Fatalf("terminate listener backend: %v", err)
	}
	recvMatching(t, l.Notifications(), ListenerResubscribed, "")
}
