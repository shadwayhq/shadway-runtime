package agent

import (
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

func TestClaimsPreserveConflictAndResolve(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	w := WorldState{}
	left := Claim{ID: "clm_left", Key: "quote_minor", Value: 390, Origin: ClaimObserved, State: ClaimVerified,
		ObservedAt: now, Provenance: []shadway.ProvenanceRef{{Kind: "evidence", Ref: "evd_left"}}}
	right := Claim{ID: "clm_right", Key: "quote_minor", Value: 425, Origin: ClaimObserved, State: ClaimVerified,
		ObservedAt: now.Add(time.Minute), Provenance: []shadway.ProvenanceRef{{Kind: "evidence", Ref: "evd_right"}}}
	if err := w.AddClaim(left); err != nil {
		t.Fatal(err)
	}
	if err := w.AddClaim(right); err != nil {
		t.Fatal(err)
	}
	if len(w.Claims) != 2 || len(w.Conflicts) != 1 {
		t.Fatalf("world = %+v, want two claims and one conflict", w)
	}
	if w.Facts[0].Status != FactContradicted || w.Facts[0].Value != 390 {
		t.Fatalf("projection = %+v, must preserve prior value and mark contradicted", w.Facts[0])
	}
	if err := w.ResolveConflict(w.Conflicts[0].ID, right.ID); err != nil {
		t.Fatal(err)
	}
	if w.Facts[0].Status != FactVerified || w.Facts[0].Value != 425 || w.Conflicts[0].Resolution != "resolved" {
		t.Fatalf("resolved world = %+v", w)
	}
}

func TestClaimsAreIdempotentAndFreshnessIsProjected(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	c := Claim{ID: "clm_1", Key: "available", Value: true, Origin: ClaimAsserted, State: ClaimVerified,
		ObservedAt: now, ValidUntil: now.Add(time.Hour)}
	w := WorldState{}
	if err := w.AddClaim(c); err != nil {
		t.Fatal(err)
	}
	if err := w.AddClaim(c); err != nil {
		t.Fatal(err)
	}
	if len(w.Claims) != 1 {
		t.Fatalf("claims = %d, want idempotent insert", len(w.Claims))
	}
	w.MarkStale(now.Add(time.Hour))
	if w.Facts[0].Status != FactStale {
		t.Fatalf("status = %s, want stale", w.Facts[0].Status)
	}
}

func TestCommitmentLifecycle(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	c := Commitment{ID: "cmt_1", Status: CommitmentOffered}
	active, err := c.Transition(CommitmentActive, "", now)
	if err != nil {
		t.Fatal(err)
	}
	done, err := active.Transition(CommitmentDischarged, CommitmentFulfilled, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != CommitmentDischarged || done.Resolution != CommitmentFulfilled {
		t.Fatalf("commitment = %+v", done)
	}
	if _, err := done.Transition(CommitmentActive, "", now); err == nil {
		t.Fatal("terminal commitment unexpectedly reactivated")
	}
}

func TestCounterpartyNegotiationLifecycle(t *testing.T) {
	counterparty := Counterparty{ID: "supplier-a", Negotiation: NegotiationIdentified}
	var err error
	counterparty, err = counterparty.TransitionNegotiation(NegotiationContacted)
	if err != nil {
		t.Fatal(err)
	}
	counterparty, err = counterparty.TransitionNegotiation(NegotiationNegotiating)
	if err != nil {
		t.Fatal(err)
	}
	counterparty, err = counterparty.TransitionNegotiation(NegotiationAgreed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := counterparty.TransitionNegotiation(NegotiationIdentified); err == nil {
		t.Fatal("negotiation moved backwards from agreed to identified")
	}
}
