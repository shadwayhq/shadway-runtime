package email_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resendtest"
)

var testNow = time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

func testSenderRef() string {
	return email.PackSender(email.Sender{FromAddress: "agent@mail.example.com", FromName: "Agent"})
}

// newChannel builds a channel-backed descriptor over the fake, returning the
// channel and its store so tests can inspect and seed records.
func newChannel(t *testing.T, srv *resendtest.Server, clock shadway.Clock) (shadway.Channel, *memStore) {
	t.Helper()
	store := newMemStore()
	return channelOver(t, srv, store, clock), store
}

// channelOver builds a channel over an existing store, so a test can drive the
// same records through two clocks.
func channelOver(t *testing.T, srv *resendtest.Server, store *memStore, clock shadway.Clock) shadway.Channel {
	t.Helper()
	p, err := email.New(email.Config{
		APIKey:  "re_test",
		BaseURL: srv.URL(),
		Store:   store,
		Clock:   clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p.Descriptor().Channel
}

func sendExec(key string) shadway.Execution {
	return shadway.Execution{
		Action: shadway.Action{Name: email.ActionSend, Params: map[string]any{
			"to":      []string{"buyer@example.com"},
			"subject": "quote",
			"body":    "please quote",
		}},
		Credentials:    shadway.Credentials{Ref: testSenderRef()},
		IdempotencyKey: key,
	}
}

// TestSendThenReplayDispatchesOnce proves the crash-replay contract: a second
// Execute under the same key returns the recorded outcome without a second send.
func TestSendThenReplayDispatchesOnce(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	ch, _ := newChannel(t, srv, memClock{now: testNow})
	ctx := context.Background()
	ex := sendExec("exec:t1:0:0")

	first, err := ch.Execute(ctx, ex)
	if err != nil || !first.OK {
		t.Fatalf("send failed: %+v %v", first, err)
	}
	if first.Output["message_id"] == "" {
		t.Fatal("no message id in output")
	}
	replay, err := ch.Execute(ctx, ex)
	if err != nil {
		t.Fatal(err)
	}
	if replay.Output["message_id"] != first.Output["message_id"] {
		t.Fatalf("replay id = %v, want %v", replay.Output["message_id"], first.Output["message_id"])
	}
	if srv.Dispatches() != 1 {
		t.Fatalf("dispatches = %d, want 1", srv.Dispatches())
	}
}

// TestReplayHashMismatchIsRejected proves a replay carrying a different payload
// under the same key is a definitive integrity failure, never a second send.
func TestReplayHashMismatchIsRejected(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	ch, _ := newChannel(t, srv, memClock{now: testNow})
	ctx := context.Background()

	if _, err := ch.Execute(ctx, sendExec("exec:t2:0:0")); err != nil {
		t.Fatal(err)
	}
	tampered := sendExec("exec:t2:0:0")
	tampered.Action.Params["subject"] = "different subject"
	res, err := ch.Execute(ctx, tampered)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != email.ErrCodeSendRejected {
		t.Fatalf("result = %+v, want rejected", res)
	}
	if srv.Dispatches() != 1 {
		t.Fatalf("dispatches = %d, want 1 (mismatch must not dispatch)", srv.Dispatches())
	}
}

// TestReplayBeyondIdempotencyWindowIsIndeterminate proves an unpromoted record
// older than the vendor's key-retention window is never re-dispatched.
func TestReplayBeyondIdempotencyWindowIsIndeterminate(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	store := newMemStore()
	ctx := context.Background()
	ex := sendExec("exec:t3:0:0")

	// Create the attempting record 25h ago via a 5xx (which the fake counts as
	// no dispatch), so its stored payload hash matches a later replay's exactly.
	past := channelOver(t, srv, store, memClock{now: testNow.Add(-25 * time.Hour)})
	srv.FailNextSend(500, "internal_server_error")
	if res, err := past.Execute(ctx, ex); err != nil || res.Err != email.ErrCodeSendIndeterminate {
		t.Fatalf("seed send = %+v %v, want indeterminate", res, err)
	}

	// Replay now, past the 24h retention window.
	now := channelOver(t, srv, store, memClock{now: testNow})
	res, err := now.Execute(ctx, ex)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != email.ErrCodeSendIndeterminate || !res.Indeterminate {
		t.Fatalf("result = %+v, want indeterminate", res)
	}
	if srv.Dispatches() != 0 {
		t.Fatalf("dispatches = %d, want 0 (stale key must not re-POST)", srv.Dispatches())
	}
}

// TestConcurrent409SurfacesTransientError proves the retryable 409 becomes a Go
// error (durable step retries), not a recorded outcome, and never a duplicate.
func TestConcurrent409SurfacesTransientError(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	ch, store := newChannel(t, srv, memClock{now: testNow})
	ctx := context.Background()

	srv.FailNextSend(409, "concurrent_idempotent_requests")
	_, err := ch.Execute(ctx, sendExec("exec:t4:0:0"))
	if err == nil {
		t.Fatal("concurrent 409 must surface a Go error so the step retries")
	}
	rec, _ := store.GetSend(ctx, "exec:t4:0:0")
	if rec.Status != email.SendAttempting {
		t.Fatalf("record status = %q, want attempting", rec.Status)
	}
}

// TestMismatch409FromVendorIsRejected proves Resend's definitive 409 (payload
// mismatch it detected) is recorded as a rejection.
func TestMismatch409FromVendorIsRejected(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	ch, _ := newChannel(t, srv, memClock{now: testNow})
	ctx := context.Background()

	srv.FailNextSend(409, "invalid_idempotent_request")
	res, err := ch.Execute(ctx, sendExec("exec:t5:0:0"))
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != email.ErrCodeSendRejected {
		t.Fatalf("result = %+v, want rejected", res)
	}
}

// TestRateLimitedRetries proves a 429 is a no-effect retryable outcome: the
// record stays attempting, and a retry under the same key sends once.
func TestRateLimitedRetries(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	ch, store := newChannel(t, srv, memClock{now: testNow})
	ctx := context.Background()
	ex := sendExec("exec:t6:0:0")

	srv.FailNextSend(429, "rate_limit_exceeded")
	res, err := ch.Execute(ctx, ex)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != email.ErrCodeRateLimited {
		t.Fatalf("result = %+v, want rate_limited", res)
	}
	rec, _ := store.GetSend(ctx, ex.IdempotencyKey)
	if rec.Status != email.SendAttempting {
		t.Fatalf("record status = %q, want attempting", rec.Status)
	}

	retry, err := ch.Execute(ctx, ex)
	if err != nil || !retry.OK {
		t.Fatalf("retry after rate limit failed: %+v %v", retry, err)
	}
	if srv.Dispatches() != 1 {
		t.Fatalf("dispatches = %d, want 1", srv.Dispatches())
	}
}

// TestServerErrorIsIndeterminate proves a 5xx leaves the send effect-unknown.
func TestServerErrorIsIndeterminate(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	ch, store := newChannel(t, srv, memClock{now: testNow})
	ctx := context.Background()
	ex := sendExec("exec:t7:0:0")

	srv.FailNextSend(500, "internal_server_error")
	res, err := ch.Execute(ctx, ex)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != email.ErrCodeSendIndeterminate || !res.Indeterminate {
		t.Fatalf("result = %+v, want indeterminate", res)
	}
	rec, _ := store.GetSend(ctx, ex.IdempotencyKey)
	if rec.Status != email.SendAttempting {
		t.Fatalf("record status = %q, want attempting", rec.Status)
	}
}

// TestGetDeliveryOwnership proves the shared platform key cannot read another
// task's mail: only the sending task, with its sender ref, sees the status.
func TestGetDeliveryOwnership(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	ch, store := newChannel(t, srv, memClock{now: testNow})
	ctx := context.Background()

	srv.SeedEmail("re_owned", "delivered", "")
	store.seed(email.SendRecord{
		IdempotencyKey: "exec:owner:0:0",
		TaskID:         "owner",
		Ref:            testSenderRef(),
		Status:         email.SendSent,
		MessageID:      "re_owned",
	})

	get := func(key, ref, id string) shadway.Result {
		res, err := ch.Execute(ctx, shadway.Execution{
			Action:         shadway.Action{Name: email.ActionGetDelivery, Params: map[string]any{"message_id": id}},
			Credentials:    shadway.Credentials{Ref: ref},
			IdempotencyKey: key,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// The owning task reads it.
	if res := get("exec:owner:1:0", testSenderRef(), "re_owned"); !res.OK || res.Output["status"] != email.StatusDelivered {
		t.Fatalf("owner read = %+v, want delivered", res)
	}
	// A different task under the same sender ref is refused.
	if res := get("exec:intruder:0:0", testSenderRef(), "re_owned"); res.OK || res.Err != email.ErrCodeReadFailed {
		t.Fatalf("foreign-task read = %+v, want read_failed", res)
	}
	// An unknown id is refused without a provider call.
	before := srv.Dispatches()
	if res := get("exec:owner:2:0", testSenderRef(), "re_unknown"); res.OK || res.Err != email.ErrCodeReadFailed {
		t.Fatalf("unknown-id read = %+v, want read_failed", res)
	}
	if srv.Dispatches() != before {
		t.Fatal("unknown-id read must make no backend call")
	}
}
