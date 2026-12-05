package storage

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func TestTrustVerifiedRecipient(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, actor, _, _ := seedAgentFor(t, s)
	trusted := TrustedRecipient{OrgID: org, Kind: "email", Destination: "owner@example.com", VerifiedBy: actor, Source: VerificationSourceIdentityProvider}
	for range 2 {
		if err := s.TrustVerifiedRecipient(ctx, trusted); err != nil {
			t.Fatal(err)
		}
	}
	if allowed, err := s.RecipientPermitted(ctx, org, "email", trusted.Destination); err != nil || !allowed {
		t.Fatalf("trusted destination denied: %v %v", allowed, err)
	}
	var source, verifiedBy string
	var deliveries int
	if err := s.pool.QueryRow(ctx, `select verification_source,verified_by,deliveries from verified_recipients where org_id=$1`, org).Scan(&source, &verifiedBy, &deliveries); err != nil {
		t.Fatal(err)
	}
	if source != VerificationSourceIdentityProvider || verifiedBy != actor || deliveries != 0 {
		t.Fatalf("source=%s verified_by=%s deliveries=%d", source, verifiedBy, deliveries)
	}
	rows, err := s.ListVerifiedRecipients(ctx, org)
	if err != nil || len(rows) != 1 {
		t.Fatalf("duplicate trust created rows: %+v %v", rows, err)
	}
	// The trusted row consumes one of the five email slots, and trust cannot
	// exceed the cap any more than a challenge can.
	for i := range 4 {
		trusted.Destination = ids.New("cap") + "@example.com"
		if err := s.TrustVerifiedRecipient(ctx, trusted); err != nil {
			t.Fatalf("slot %d: %v", i, err)
		}
	}
	trusted.Destination = "sixth@example.com"
	if err := s.TrustVerifiedRecipient(ctx, trusted); !errors.Is(err, ErrRecipientLimit) {
		t.Fatalf("sixth trusted recipient: %v", err)
	}
	// Revoking frees a slot; re-trusting the revoked destination reuses its row.
	if err := s.RevokeVerifiedRecipient(ctx, org, rows[0].ID, ids.New("test")); err != nil {
		t.Fatal(err)
	}
	trusted.Destination = "owner@example.com"
	if err := s.TrustVerifiedRecipient(ctx, trusted); err != nil {
		t.Fatal(err)
	}
	if allowed, err := s.RecipientPermitted(ctx, org, "email", trusted.Destination); err != nil || !allowed {
		t.Fatalf("re-trusted destination denied: %v %v", allowed, err)
	}
	trusted.Source = VerificationSourceChallenge
	if err := s.TrustVerifiedRecipient(ctx, trusted); err == nil {
		t.Fatal("challenge source accepted without a challenge")
	}
}

func TestRecipientOwnershipAttemptsAndRevocation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	proof := bytes.Repeat([]byte{1}, 32)
	request := RecipientChallengeRequest{OrgID: org, Kind: "email", Destination: "owner@example.com", ChallengeID: ids.New("challenge"), ProofHash: proof}
	first, err := s.ClaimRecipientChallenge(ctx, request)
	if err != nil || !first.Fresh {
		t.Fatalf("claim=%+v %v", first, err)
	}
	replay, err := s.ClaimRecipientChallenge(ctx, request)
	if err != nil || replay.Fresh || !replay.ExpiresAt.Equal(first.ExpiresAt) {
		t.Fatalf("replay=%+v %v", replay, err)
	}
	pending, err := s.ListVerifiedRecipients(ctx, org)
	if err != nil || len(pending) != 1 || pending[0].Status != "pending" || pending[0].ChallengeID == nil || *pending[0].ChallengeID != request.ChallengeID {
		t.Fatalf("pending list=%+v %v", pending, err)
	}
	other, _, _, _ := seedAgentFor(t, s)
	if err := s.VerifyRecipient(ctx, other, request.ChallengeID, proof, ids.New("test")); !errors.Is(err, ErrRecipientProof) {
		t.Fatalf("cross tenant verification=%v", err)
	}
	for range 5 {
		if err := s.VerifyRecipient(ctx, org, request.ChallengeID, bytes.Repeat([]byte{2}, 32), ids.New("test")); !errors.Is(err, ErrRecipientProof) {
			t.Fatalf("wrong proof=%v", err)
		}
	}
	if err := s.VerifyRecipient(ctx, org, request.ChallengeID, proof, ids.New("test")); !errors.Is(err, ErrRecipientProof) {
		t.Fatalf("attempt limit bypassed=%v", err)
	}
	request.ChallengeID = ids.New("challenge")
	if _, err := s.ClaimRecipientChallenge(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyRecipient(ctx, org, request.ChallengeID, proof, ids.New("test")); err != nil {
		t.Fatal(err)
	}
	if allowed, err := s.RecipientPermitted(ctx, org, "email", request.Destination); err != nil || !allowed {
		t.Fatalf("verified destination denied: %v", err)
	}
	rows, err := s.ListVerifiedRecipients(ctx, org)
	if err != nil || len(rows) != 1 || rows[0].Status != "verified" || rows[0].ChallengeID != nil {
		t.Fatalf("list=%+v %v", rows, err)
	}
	if err := s.RevokeVerifiedRecipient(ctx, org, rows[0].ID, ids.New("test")); err != nil {
		t.Fatal(err)
	}
	if allowed, err := s.RecipientPermitted(ctx, org, "email", request.Destination); err != nil || allowed {
		t.Fatalf("revocation not immediate: %v", err)
	}
	if err := s.VerifyRecipient(ctx, org, request.ChallengeID, proof, ids.New("test")); !errors.Is(err, ErrRecipientProof) {
		t.Fatalf("old proof undid revocation: %v", err)
	}
	replay, err = s.ClaimRecipientChallenge(ctx, request)
	if err != nil || replay.Fresh {
		t.Fatalf("revoked challenge redelivered: %+v %v", replay, err)
	}
	request.ChallengeID = ids.New("challenge")
	if _, err := s.ClaimRecipientChallenge(ctx, request); err != nil {
		t.Fatal(err)
	}
	request.ChallengeID = ids.New("challenge")
	if _, err := s.ClaimRecipientChallenge(ctx, request); !errors.Is(err, ErrRecipientLimit) {
		t.Fatalf("fourth delivery accepted: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `delete from verified_recipients where org_id=$1`, org); err == nil {
		t.Fatal("delivery budget erased by deletion")
	}
}

func TestRecipientRegistryCapacityIsConcurrent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	const callers = 15
	failures := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, failures[i] = s.ClaimRecipientChallenge(ctx, RecipientChallengeRequest{OrgID: org, Kind: "email", Destination: ids.New("recipient") + "@example.com", ChallengeID: ids.New("challenge"), ProofHash: bytes.Repeat([]byte{1}, 32)})
		}()
	}
	wg.Wait()
	allowed := 0
	for _, err := range failures {
		if err == nil {
			allowed++
			continue
		}
		if !errors.Is(err, ErrRecipientLimit) {
			t.Fatal(err)
		}
	}
	if allowed != 5 {
		t.Fatalf("registered=%d, want 5", allowed)
	}
}

func TestRecipientChallengeExpiresAndAccountDeliveryCap(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	request := RecipientChallengeRequest{OrgID: org, Kind: "email", Destination: "first@example.com", ChallengeID: ids.New("challenge"), ProofHash: bytes.Repeat([]byte{1}, 32)}
	if _, err := s.ClaimRecipientChallenge(ctx, request); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `update verified_recipients set challenge_expires_at=now()-interval '1 second' where org_id=$1`, org); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyRecipient(ctx, org, request.ChallengeID, request.ProofHash, ids.New("test")); !errors.Is(err, ErrRecipientProof) {
		t.Fatalf("expired challenge accepted: %v", err)
	}
	for range 9 {
		rows, err := s.ListVerifiedRecipients(ctx, org)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if err := s.RevokeVerifiedRecipient(ctx, org, row.ID, ids.New("test")); err != nil {
				t.Fatal(err)
			}
		}
		request.Destination = ids.New("recipient") + "@example.com"
		request.ChallengeID = ids.New("challenge")
		if _, err := s.ClaimRecipientChallenge(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	request.Destination = "eleventh@example.com"
	request.ChallengeID = ids.New("challenge")
	if _, err := s.ClaimRecipientChallenge(ctx, request); !errors.Is(err, ErrRecipientLimit) {
		t.Fatalf("account delivery ceiling bypassed: %v", err)
	}
}

func TestRecipientMutationReplayDoesNotRepeatSideEffects(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	proof := bytes.Repeat([]byte{1}, 32)
	request := RecipientChallengeRequest{OrgID: org, Kind: "email", Destination: "replay@example.com", ChallengeID: ids.New("challenge"), ProofHash: proof}
	if _, err := s.ClaimRecipientChallenge(ctx, request); err != nil {
		t.Fatal(err)
	}
	wrong := bytes.Repeat([]byte{2}, 32)
	for range 6 {
		if err := s.VerifyRecipient(ctx, org, request.ChallengeID, wrong, "same-attempt"); !errors.Is(err, ErrRecipientProof) {
			t.Fatalf("wrong proof: %v", err)
		}
	}
	rows, err := s.ListVerifiedRecipients(ctx, org)
	if err != nil || len(rows) != 1 || rows[0].AttemptsRemaining != 4 {
		t.Fatalf("replayed attempts: %+v %v", rows, err)
	}
	if err := s.VerifyRecipient(ctx, org, request.ChallengeID, proof, "same-attempt"); !errors.Is(err, ErrBillingCommandConflict) {
		t.Fatalf("changed proof: %v", err)
	}
	if err := s.VerifyRecipient(ctx, org, request.ChallengeID, proof, "correct-attempt"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeVerifiedRecipient(ctx, org, rows[0].ID, "revoke-once"); err != nil {
		t.Fatal(err)
	}
	request.ChallengeID = ids.New("challenge")
	if _, err := s.ClaimRecipientChallenge(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyRecipient(ctx, org, request.ChallengeID, proof, "new-verification"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeVerifiedRecipient(ctx, org, rows[0].ID, "revoke-once"); err != nil {
		t.Fatal(err)
	}
	allowed, err := s.RecipientPermitted(ctx, org, request.Kind, request.Destination)
	if err != nil || !allowed {
		t.Fatalf("old revocation affected new verification: %v %v", allowed, err)
	}
}
