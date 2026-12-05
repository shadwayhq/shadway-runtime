package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// finishedConversation creates a job that texted a contact and finished, then
// records and claims the contact's new text, as the router would before
// reopening.
func finishedConversation(t *testing.T, svc *service.Mandates, store *storage.Store, orgID, actorID, agentID string, expiresAt time.Time) (storage.Mandate, storage.SettleLease) {
	t.Helper()
	ctx := context.Background()
	created, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "confirm the delivery date", ExpiresAt: &expiresAt,
	})
	if err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}
	res, err := store.CreateManagedResource(ctx, storage.NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number", Provider: "phone", IdempotencyKey: ids.New("idem"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs := randomE164(), randomE164()
	if _, err := store.CreatePhoneNumber(ctx, storage.NewPhoneNumber{
		OrgID: orgID, Mode: "test", ResourceID: res.ID, E164: ours, AssignmentStatus: storage.PhoneAvailable,
	}); err != nil {
		t.Fatal(err)
	}
	sent := expiresAt.Add(-time.Hour)
	conv, err := store.OpenOutboundConversation(ctx, storage.OutboundOpen{
		OrgID: orgID, Mode: "test", MandateID: created.ID, WorkspaceAddress: ours, ContactAddress: theirs, At: sent,
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `update mandates set status = 'completed' where id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}
	received := sent.Add(48 * time.Hour)
	if _, err := store.RecordInbound(ctx, storage.InboundRecord{
		ProviderMessageID: ids.New("msg"), WorkspaceAddress: ours, ContactAddress: theirs,
		Body: "Can we move it to Friday?", OccurredAt: received, RouteAt: received,
	}); err != nil {
		t.Fatal(err)
	}
	for {
		m, err := store.ClaimInboundMessage(ctx, ids.New("rtl"), received.Add(time.Minute), received.Add(2*time.Minute))
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if m.ConversationID == conv.ID {
			head, err := store.GetMandate(ctx, created.ID, orgID, "test")
			if err != nil {
				t.Fatal(err)
			}
			return head, storage.SettleLease{ID: m.ID, LeaseToken: m.LeaseToken, ConversationID: conv.ID, Disposition: "reopened"}
		}
	}
}

func randomE164() string { return fmt.Sprintf("+1415%07d", rand.IntN(10_000_000)) }

// TestReopenMandateSignsAFreshExpiry proves a reopened job gets a new signed
// authority version whose expiry is measured from the reopen, not from the
// original run, and that its next run starts on the text that reopened it.
func TestReopenMandateSignsAFreshExpiry(t *testing.T) {
	_, starter, sig, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	// created_at is stamped by the database, so the clock must agree with it
	// for the original lifetime to measure correctly.
	createdAt := time.Now().UTC().Truncate(time.Second)
	svc := service.NewMandates(store, sig, fakeModels{ok: true}, starter, fixedClock{t: createdAt},
		sourcecatalog.New(store, fixedClock{t: createdAt}, sourcecatalog.Options{}), nil)
	head, lease := finishedConversation(t, svc, store, orgID, actorID, agentID, createdAt.Add(2*time.Hour))

	reopenedAt := createdAt.Add(3 * 24 * time.Hour)
	later := service.NewMandates(store, sig, fakeModels{ok: true}, starter, fixedClock{t: reopenedAt},
		sourcecatalog.New(store, fixedClock{t: reopenedAt}, sourcecatalog.Options{}), nil)
	wake := agent.EventSignal(shadway.ExternalEvent{Capability: "sms", Kind: "sms.received",
		Payload: map[string]any{"body": "Can we move it to Friday?"}})
	taskID, err := later.ReopenMandate(ctx, service.ReopenRequest{
		OrgID: orgID, Mode: "test", MandateID: head.ID, Reason: "a new text", Wake: wake, Message: lease,
	})
	if err != nil {
		t.Fatalf("ReopenMandate: %v", err)
	}
	if taskID != head.ID+"/r2" || starter.started[len(starter.started)-1] != taskID {
		t.Errorf("task %q, started %v", taskID, starter.started)
	}

	tm, err := store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var signed shadway.Mandate
	if err := json.Unmarshal(tm.SignedDocument, &signed); err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(sig); err != nil {
		t.Fatalf("reopened authority does not verify: %v", err)
	}
	// Within a few seconds: the lifetime is measured from the database's own
	// created_at, which trails the test clock by the time the insert took.
	if want := reopenedAt.Add(2 * time.Hour); signed.ExpiresAt.Sub(want).Abs() > 5*time.Second || signed.Version != 2 {
		t.Errorf("signed v%d expires %v, want v2 expiring %v", signed.Version, signed.ExpiresAt, want)
	}

	st, err := store.LoadState(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if st.PendingWake == nil || st.PendingWake.Data["kind"] != "sms.received" {
		t.Errorf("new run state pending wake = %+v, want the text", st.PendingWake)
	}

	// A second reopen of the now-live job is refused rather than stacked.
	if _, err := later.ReopenMandate(ctx, service.ReopenRequest{
		OrgID: orgID, Mode: "test", MandateID: head.ID, Wake: wake, Message: lease,
	}); !errors.Is(err, service.ErrNotReopenable) {
		t.Errorf("second reopen err = %v, want ErrNotReopenable", err)
	}
}
