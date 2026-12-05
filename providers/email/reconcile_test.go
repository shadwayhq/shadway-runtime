package email_test

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resendtest"
)

func newReconciler(t *testing.T, srv *resendtest.Server) (shadway.Reconciler, *memStore) {
	t.Helper()
	store := newMemStore()
	p, err := email.New(email.Config{
		APIKey:  "re_test",
		BaseURL: srv.URL(),
		Store:   store,
		Clock:   memClock{now: testNow},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p.Descriptor().Reconciler, store
}

func sendReconcileExec(key string) shadway.Execution {
	return shadway.Execution{
		Action:         shadway.Action{Name: email.ActionSend},
		Credentials:    shadway.Credentials{Ref: testSenderRef()},
		IdempotencyKey: key,
	}
}

// TestReconcileConfirmsAndEnriches proves a promoted send is confirmed and its
// missing RFC Message-ID is filled from Resend during reconciliation.
func TestReconcileConfirmsAndEnriches(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	r, store := newReconciler(t, srv)
	ctx := context.Background()

	srv.SeedEmail("re_5", "delivered", "<Xyz@Mail.Example.COM>")
	store.seed(email.SendRecord{
		IdempotencyKey: "exec:tr:0:0", TaskID: "tr", Ref: testSenderRef(),
		Status: email.SendSent, MessageID: "re_5", // RFCMessageID intentionally empty
	})

	obs, err := r.Reconcile(ctx, sendReconcileExec("exec:tr:0:0"), shadway.Result{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if obs.Status != shadway.ObservationConfirmed {
		t.Fatalf("status = %v, want confirmed", obs.Status)
	}
	if obs.Output["rfc_message_id"] != "Xyz@mail.example.com" {
		t.Fatalf("rfc = %v, want canonicalized enrichment", obs.Output["rfc_message_id"])
	}
	// The enrichment is persisted for later replays.
	rec, _ := store.GetSend(ctx, "exec:tr:0:0")
	if rec.RFCMessageID != "Xyz@mail.example.com" {
		t.Fatalf("record rfc = %q, want persisted", rec.RFCMessageID)
	}
}

// TestReconcileRefutesMissingIntent proves a send with no recorded intent is
// refuted — nothing could have been dispatched.
func TestReconcileRefutesMissingIntent(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	r, _ := newReconciler(t, srv)

	obs, err := r.Reconcile(context.Background(), sendReconcileExec("exec:none:0:0"), shadway.Result{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if obs.Status != shadway.ObservationRefuted {
		t.Fatalf("status = %v, want refuted", obs.Status)
	}
}

// TestReconcileUnknownForUncapturedSend proves an attempting record with no id
// is honestly unknown — Resend offers no lookup by idempotency key.
func TestReconcileUnknownForUncapturedSend(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	r, store := newReconciler(t, srv)

	store.seed(email.SendRecord{
		IdempotencyKey: "exec:tu:0:0", TaskID: "tu", Ref: testSenderRef(),
		Status: email.SendAttempting,
	})
	obs, err := r.Reconcile(context.Background(), sendReconcileExec("exec:tu:0:0"), shadway.Result{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if obs.Status != shadway.ObservationUnknown {
		t.Fatalf("status = %v, want unknown", obs.Status)
	}
}
