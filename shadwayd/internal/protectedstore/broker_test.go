package protectedstore

import (
	"bytes"
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// These are integration tests against a real Postgres; they self-skip when
// SHADWAYD_TEST_DATABASE_URL is unset (see newTestStore). Each test seeds fresh
// random subjects and actors so runs never collide on append-only rows.

// vaultSSN stores an SSN under a subject and grants an actor membership, returning
// everything the broker needs to disclose it. The actor is an owner of the
// subject unless the caller wants an outsider.
func vaultSSN(t *testing.T, b *Broker, plaintext string) (valueID, subjectID, actorID string) {
	t.Helper()
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, b.store)
	actorID = ids.New("act")
	if err := b.store.AddMembership(ctx, subjectID, actorID, "owner"); err != nil {
		t.Fatalf("AddMembership: %v", err)
	}
	meta, err := b.store.PutValue(ctx, PutValueParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID,
		SlotKey: "identity.ssn", Kind: protecteddata.KindSSN, Plaintext: []byte(plaintext),
	})
	if err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	return meta.ID, subjectID, actorID
}

// browserIntent builds a full-projection browser-field disclosure of a value to a
// destination, for a child operation the caller names so replay can reuse it.
func browserIntent(valueID, childOp, destination string, proj protecteddata.Projection) protecteddata.DisclosureIntent {
	return protecteddata.DisclosureIntent{
		ValueID:          valueID,
		ChildOperationID: childOp,
		Capability:       "portal.fill",
		Sink:             protecteddata.SinkBrowserField,
		Destination:      destination,
		Field:            "input#ssn",
		Projection:       proj,
	}
}

func eventCount(t *testing.T, b *Broker, valueID, event string) int {
	t.Helper()
	var n int
	if err := b.store.pool.QueryRow(context.Background(),
		`select count(*) from protected.access_events where value_id = $1 and event = $2`, valueID, event,
	).Scan(&n); err != nil {
		t.Fatalf("count %s events: %v", event, err)
	}
	return n
}

func TestAuthorize_NeedsApprovalWithoutConsent(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID := vaultSSN(t, b, "123-45-6789")

	intent := browserIntent(valueID, "op1", "https://portal.aetna.com/login", protecteddata.ProjectionFull)
	dec, err := b.Authorize(ctx, intent, actorID)
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if dec.Outcome != OutcomeNeedsApproval {
		t.Fatalf("outcome = %v, want NeedsApproval", dec.Outcome)
	}
	// A pending decision records nothing: no authorization exists yet.
	if eventCount(t, b, valueID, "authorized")+eventCount(t, b, valueID, "denied") != 0 {
		t.Fatal("a needs-approval decision recorded an authorization event, want none")
	}
}

func TestApprove_RememberThenAutoAuthorize(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID := vaultSSN(t, b, "123-45-6789")

	// The proposed origin carries a path; the broker canonicalizes it to the
	// origin, and the consent rule remembers that verified form.
	intent := browserIntent(valueID, "op1", "https://portal.aetna.com/login?x=1", protecteddata.ProjectionFull)
	auth, err := b.ApproveDisclosure(ctx, intent, actorID, "apr_1", true)
	if err != nil {
		t.Fatalf("ApproveDisclosure: %v", err)
	}
	if auth.Status != protecteddata.StatusAuthorized || auth.Intent.Destination != "https://portal.aetna.com" {
		t.Fatalf("auth = %+v, want authorized with canonical origin", auth)
	}

	// A later, distinct child operation to the same origin now auto-authorizes off
	// the standing rule, no approval needed.
	next := browserIntent(valueID, "op2", "https://portal.aetna.com/account", protecteddata.ProjectionFull)
	dec, err := b.Authorize(ctx, next, actorID)
	if err != nil {
		t.Fatalf("Authorize after remember: %v", err)
	}
	if dec.Outcome != OutcomeAuthorized {
		t.Fatalf("outcome = %v, want Authorized by the standing rule", dec.Outcome)
	}
	if dec.Authorization.DecidedBy[:12] != "consent_rule" {
		t.Fatalf("decided_by = %q, want a consent_rule", dec.Authorization.DecidedBy)
	}
}

func TestAuthorize_DeniesOutsider(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, _ := vaultSSN(t, b, "123-45-6789")

	// An actor with no membership over the subject cannot disclose its values.
	intent := browserIntent(valueID, "op1", "https://portal.aetna.com", protecteddata.ProjectionFull)
	dec, err := b.Authorize(ctx, intent, ids.New("act"))
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if dec.Outcome != OutcomeDenied {
		t.Fatalf("outcome = %v, want Denied for an outsider", dec.Outcome)
	}
	if eventCount(t, b, valueID, "denied") != 1 {
		t.Fatal("a denial was not recorded")
	}
}

func TestMaterialize_RoundTripAndIdempotentReplay(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID := vaultSSN(t, b, "123-45-6789")

	intent := browserIntent(valueID, "op1", "https://portal.aetna.com", protecteddata.ProjectionFull)
	auth, err := b.ApproveDisclosure(ctx, intent, actorID, "apr_1", false)
	if err != nil {
		t.Fatalf("ApproveDisclosure: %v", err)
	}

	pt, err := b.Materialize(ctx, auth.ID)
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	if !bytes.Equal(pt.Bytes(), []byte("123-45-6789")) {
		t.Fatalf("materialized %q, want the SSN", pt.Bytes())
	}
	pt.Clear()

	// A replay of the same authorization is the same attempt: it returns the same
	// plaintext and records the requested/materialized events only once.
	pt2, err := b.Materialize(ctx, auth.ID)
	if err != nil {
		t.Fatalf("Materialize replay: %v", err)
	}
	if !bytes.Equal(pt2.Bytes(), []byte("123-45-6789")) {
		t.Fatalf("replay materialized %q, want the SSN", pt2.Bytes())
	}
	pt2.Clear()
	if got := eventCount(t, b, valueID, "requested"); got != 1 {
		t.Fatalf("requested events = %d, want 1 across the replay", got)
	}
	if got := eventCount(t, b, valueID, "materialized"); got != 1 {
		t.Fatalf("materialized events = %d, want 1 across the replay", got)
	}
}

func TestMaterialize_Last4Projection(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID := vaultSSN(t, b, "123-45-6789")

	intent := browserIntent(valueID, "op1", "https://portal.aetna.com", protecteddata.ProjectionLast4)
	auth, err := b.ApproveDisclosure(ctx, intent, actorID, "apr_1", false)
	if err != nil {
		t.Fatalf("ApproveDisclosure: %v", err)
	}
	pt, err := b.Materialize(ctx, auth.ID)
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	defer pt.Clear()
	if !bytes.Equal(pt.Bytes(), []byte("6789")) {
		t.Fatalf("last4 = %q, want 6789", pt.Bytes())
	}
}

func TestMaterialize_DifferentChildOpIsANewAttempt(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID := vaultSSN(t, b, "123-45-6789")

	auth1, err := b.ApproveDisclosure(ctx, browserIntent(valueID, "op1", "https://portal.aetna.com", protecteddata.ProjectionFull), actorID, "apr_1", false)
	if err != nil {
		t.Fatalf("approve op1: %v", err)
	}
	auth2, err := b.ApproveDisclosure(ctx, browserIntent(valueID, "op2", "https://portal.aetna.com", protecteddata.ProjectionFull), actorID, "apr_2", false)
	if err != nil {
		t.Fatalf("approve op2: %v", err)
	}
	if _, err := b.Materialize(ctx, auth1.ID); err != nil {
		t.Fatalf("materialize op1: %v", err)
	}
	if _, err := b.Materialize(ctx, auth2.ID); err != nil {
		t.Fatalf("materialize op2: %v", err)
	}
	// Two distinct child operations are two attempts, so two requested events.
	if got := eventCount(t, b, valueID, "requested"); got != 2 {
		t.Fatalf("requested events = %d, want 2 for two child operations", got)
	}
}

func TestMarkDelivered_Idempotent(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID := vaultSSN(t, b, "123-45-6789")

	auth, err := b.ApproveDisclosure(ctx, browserIntent(valueID, "op1", "https://portal.aetna.com", protecteddata.ProjectionFull), actorID, "apr_1", false)
	if err != nil {
		t.Fatalf("ApproveDisclosure: %v", err)
	}
	if _, err := b.Materialize(ctx, auth.ID); err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	if err := b.MarkDelivered(ctx, auth.ID); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}
	if err := b.MarkDelivered(ctx, auth.ID); err != nil {
		t.Fatalf("second MarkDelivered: %v", err)
	}
	if got := eventCount(t, b, valueID, "delivered"); got != 1 {
		t.Fatalf("delivered events = %d, want 1", got)
	}
}

func TestMaterialize_RefusesErasedValue(t *testing.T) {
	b := NewBroker(newTestStore(t), NewGuard(nil))
	ctx := context.Background()
	valueID, _, actorID := vaultSSN(t, b, "123-45-6789")

	// Authorize while live, then crypto-erase before materializing: the broker
	// must refuse rather than hand back a value whose key is gone.
	auth, err := b.ApproveDisclosure(ctx, browserIntent(valueID, "op1", "https://portal.aetna.com", protecteddata.ProjectionFull), actorID, "apr_1", false)
	if err != nil {
		t.Fatalf("ApproveDisclosure: %v", err)
	}
	scope, err := b.loadScope(ctx, valueID)
	if err != nil {
		t.Fatalf("loadScope: %v", err)
	}
	if err := b.store.DeleteValue(ctx, scope.orgID, scope.mode, valueID, actorID); err != nil {
		t.Fatalf("DeleteValue: %v", err)
	}
	if _, err := b.Materialize(ctx, auth.ID); err == nil {
		t.Fatal("Materialize succeeded on a crypto-erased value, want failure")
	}
}
