package storage

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestModelConnectionRotationsAndRevocationAreIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	first, err := s.PutModelConnection(ctx, org, "anthropic", bytes.Repeat([]byte{1}, 64), bytes.Repeat([]byte{1}, 32), "create-key")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.PutModelConnection(ctx, org, "anthropic", bytes.Repeat([]byte{2}, 64), bytes.Repeat([]byte{1}, 32), "create-key")
	if err != nil || replay.ID != first.ID || replay.Version != 1 {
		t.Fatalf("create replay: %+v %v", replay, err)
	}
	if _, err := s.PutModelConnection(ctx, org, "anthropic", bytes.Repeat([]byte{2}, 64), bytes.Repeat([]byte{2}, 32), "create-key"); !errors.Is(err, ErrBillingCommandConflict) {
		t.Fatalf("changed credential replay: %v", err)
	}
	if err := s.RevokeModelConnection(ctx, org, first.ID, "revoke-key"); err != nil {
		t.Fatal(err)
	}
	revoked, err := s.ModelConnection(ctx, org, "anthropic")
	if err != nil || revoked.Status != "revoked" || len(revoked.EncryptedKey) != 0 {
		t.Fatalf("revoked: %+v %v", revoked, err)
	}
	rotated, err := s.PutModelConnection(ctx, org, "anthropic", bytes.Repeat([]byte{3}, 64), bytes.Repeat([]byte{3}, 32), "rotate-key")
	if err != nil || rotated.ID != first.ID || rotated.Version != 3 {
		t.Fatalf("rotation: %+v %v", rotated, err)
	}
	if err := s.RevokeModelConnection(ctx, org, first.ID, "revoke-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutModelConnection(ctx, org, "anthropic", bytes.Repeat([]byte{1}, 64), bytes.Repeat([]byte{1}, 32), "create-key"); err != nil {
		t.Fatal(err)
	}
	current, err := s.ModelConnection(ctx, org, "anthropic")
	if err != nil || current.Status != "active" || current.Version != 3 || !bytes.Equal(current.EncryptedKey, bytes.Repeat([]byte{3}, 64)) {
		t.Fatal("old command changed current key")
	}
	other, _, _, _ := seedAgentFor(t, s)
	if _, err := s.ModelConnection(ctx, other, "anthropic"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant credential: %v", err)
	}
}
