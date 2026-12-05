package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// randE164 returns a random North American E.164 number, so repeat runs against a
// persistent test database never collide on the phone_numbers e164 unique index.
func randE164(t *testing.T) string {
	t.Helper()
	n, err := rand.Int(rand.Reader, big.NewInt(10_000_000_000))
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("+1%010d", n.Int64())
}

// seedPhoneOrg inserts an org and an agent and returns their ids — the FK
// prerequisites a phone_numbers row needs.
func seedPhoneOrg(t *testing.T, s *Store) (orgID, agentID string) {
	t.Helper()
	ctx := context.Background()
	orgID = ids.New("org")
	if err := s.CreateOrganization(ctx, orgID, "Test Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	agentID = ids.New("agt")
	if _, err := s.pool.Exec(ctx,
		`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`,
		agentID, orgID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	return orgID, agentID
}

// seedPhoneNumber creates a backing phone_number resource and an available pool
// row with a random E.164, returning the pool row.
func seedPhoneNumber(t *testing.T, s *Store, orgID string) PhoneNumber {
	t.Helper()
	ctx := context.Background()
	e164 := randE164(t)
	res, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number",
		Provider: "phone", IdempotencyKey: ids.New("idem"),
	})
	if err != nil {
		t.Fatalf("seed phone resource: %v", err)
	}
	pn, err := s.CreatePhoneNumber(ctx, NewPhoneNumber{
		OrgID: orgID, Mode: "test", ResourceID: res.ID, E164: e164, AssignmentStatus: PhoneAvailable,
	})
	if err != nil {
		t.Fatalf("seed phone number: %v", err)
	}
	return pn
}

// TestPhonePoolClaimIsExclusive proves a claim takes exactly one available number
// and a claim against an empty pool reports ErrPhonePoolEmpty rather than blocking
// or returning a stale row.
func TestPhonePoolClaimIsExclusive(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, agentID := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)

	claimed, err := s.ClaimAvailablePhoneNumber(ctx, orgID, "test", agentID)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claimed.ID != pn.ID || claimed.AssignmentStatus != PhoneAssigning || claimed.DesiredAgentID != agentID {
		t.Fatalf("claimed = %+v, want %s assigning toward %s", claimed, pn.ID, agentID)
	}
	// The pool is now empty: a second claim must report that, not reuse the row.
	if _, err := s.ClaimAvailablePhoneNumber(ctx, orgID, "test", agentID); !errors.Is(err, ErrPhonePoolEmpty) {
		t.Fatalf("second claim = %v, want ErrPhonePoolEmpty", err)
	}
}

// TestPhoneTransitionGuard proves a guarded transition lands only from the
// expected status and reports ErrPhoneStateConflict otherwise, so a stale
// convergence pass cannot drive a row it no longer owns.
func TestPhoneTransitionGuard(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, agentID := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)

	claimed, err := s.ClaimAvailablePhoneNumber(ctx, orgID, "test", agentID)
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := s.TransitionPhoneNumber(ctx, PhoneNumberTransition{
		ID: claimed.ID, OrgID: orgID, Mode: "test", From: PhoneAssigning, To: PhoneAssigned,
		AssignedAgentID: agentID,
	})
	if err != nil {
		t.Fatalf("assign: %v", err)
	}
	if assigned.AssignmentStatus != PhoneAssigned || assigned.AssignedAgentID != agentID {
		t.Fatalf("assigned = %+v, want assigned to %s", assigned, agentID)
	}
	// A transition whose From no longer matches the row loses.
	if _, err := s.TransitionPhoneNumber(ctx, PhoneNumberTransition{
		ID: pn.ID, OrgID: orgID, Mode: "test", From: PhoneAssigning, To: PhoneAssigned,
	}); !errors.Is(err, ErrPhoneStateConflict) {
		t.Fatalf("stale transition = %v, want ErrPhoneStateConflict", err)
	}
}

// TestPhoneOneNumberPerAgent proves the partial unique index refuses a second
// number bound to the same agent.
func TestPhoneOneNumberPerAgent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, agentID := seedPhoneOrg(t, s)
	first := seedPhoneNumber(t, s, orgID)
	second := seedPhoneNumber(t, s, orgID)

	if _, err := s.TransitionPhoneNumber(ctx, PhoneNumberTransition{
		ID: first.ID, OrgID: orgID, Mode: "test", From: PhoneAvailable, To: PhoneAssigned, AssignedAgentID: agentID,
	}); err != nil {
		t.Fatalf("assign first: %v", err)
	}
	if _, err := s.TransitionPhoneNumber(ctx, PhoneNumberTransition{
		ID: second.ID, OrgID: orgID, Mode: "test", From: PhoneAvailable, To: PhoneAssigned, AssignedAgentID: agentID,
	}); err == nil {
		t.Fatal("second number bound to the same agent should violate the unique index")
	}
}

// TestPhoneQuarantineExpiry proves the sweep query returns only numbers whose
// cooldown has elapsed.
func TestPhoneQuarantineExpiry(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedPhoneOrg(t, s)
	ready := seedPhoneNumber(t, s, orgID)
	waiting := seedPhoneNumber(t, s, orgID)

	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	if _, err := s.TransitionPhoneNumber(ctx, PhoneNumberTransition{
		ID: ready.ID, OrgID: orgID, Mode: "test", From: PhoneAvailable, To: PhoneQuarantined, QuarantinedUntil: &past,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionPhoneNumber(ctx, PhoneNumberTransition{
		ID: waiting.ID, OrgID: orgID, Mode: "test", From: PhoneAvailable, To: PhoneQuarantined, QuarantinedUntil: &future,
	}); err != nil {
		t.Fatal(err)
	}
	// The sweep is a global scan (not tenant-scoped), so assert on membership of
	// this test's own rows rather than the total, which other rows can inflate.
	expired, err := s.ListExpiredQuarantinePhoneNumbers(ctx, now, 1000)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, pn := range expired {
		found[pn.ID] = true
	}
	if !found[ready.ID] {
		t.Fatalf("expired sweep missing the elapsed number %s", ready.ID)
	}
	if found[waiting.ID] {
		t.Fatalf("expired sweep returned the still-cooling number %s", waiting.ID)
	}
}

// TestPhoneActiveTaskPinGuard proves a number still pinned by a running mandate
// reports a live pin, so the converger can refuse to unbind or release it.
func TestPhoneActiveTaskPinGuard(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	res, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number", Provider: "phone", IdempotencyKey: ids.New("idem"),
	})
	if err != nil {
		t.Fatal(err)
	}

	if n, err := s.CountActiveTaskPinsForResource(ctx, res.ID); err != nil || n != 0 {
		t.Fatalf("unpinned count = %d err %v, want 0", n, err)
	}
	if _, err := s.PutTaskResourcePin(ctx, taskID, "phone", res.ID); err != nil {
		t.Fatal(err)
	}
	// The seeded mandate is 'working', so its pin counts as active.
	if n, err := s.CountActiveTaskPinsForResource(ctx, res.ID); err != nil || n != 1 {
		t.Fatalf("pinned count = %d err %v, want 1", n, err)
	}
}
