package storage

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

func TestModelPolicyRoundTrip(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	if _, err := s.ModelPolicy(ctx, org); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unset policy: %v", err)
	}
	def := "anthropic/claude-sonnet-5"
	saved, err := s.PutModelPolicy(ctx, org, "human", ModelPolicy{DefaultModel: &def, AllowedModels: []string{def, "dashscope/qwen3.8-max"}, CustomerKeysOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ModelPolicy(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if *got.DefaultModel != def || !slices.Equal(got.AllowedModels, saved.AllowedModels) || !got.CustomerKeysOnly || got.UpdatedAt.IsZero() {
		t.Fatalf("policy = %+v", got)
	}
	// Null means every model and must stay distinct from an allowlist.
	if _, err := s.PutModelPolicy(ctx, org, "human", ModelPolicy{}); err != nil {
		t.Fatal(err)
	}
	got, err = s.ModelPolicy(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if got.DefaultModel != nil || got.AllowedModels != nil || got.CustomerKeysOnly {
		t.Fatalf("cleared policy = %+v", got)
	}
	if _, err := s.PutModelPolicy(ctx, org, "human", ModelPolicy{AllowedModels: []string{}}); err == nil {
		t.Fatal("the table accepted an empty allowlist")
	}
}

func TestModelConnectionHealth(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	created, err := s.PutModelConnection(ctx, org, "anthropic", bytes.Repeat([]byte{1}, 64), bytes.Repeat([]byte{1}, 32), "create")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.MarkModelConnectionUsed(ctx, org, created.ID, created.Version, at); err != nil {
		t.Fatal(err)
	}
	// Within a minute of the recorded use, another instance's write is dropped.
	if err := s.MarkModelConnectionUsed(ctx, org, created.ID, created.Version, at.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkModelConnectionFailed(ctx, org, created.ID, created.Version, at.Add(time.Second), "Anthropic rejected the key."); err != nil {
		t.Fatal(err)
	}
	row := onlyConnection(t, s, org)
	if row.LastUsedAt == nil || !row.LastUsedAt.Equal(at) || row.LastErrorAt == nil || row.LastError == nil || *row.LastError != "Anthropic rejected the key." {
		t.Fatalf("health = %+v", row)
	}

	rotated, err := s.PutModelConnection(ctx, org, "anthropic", bytes.Repeat([]byte{2}, 64), bytes.Repeat([]byte{2}, 32), "rotate")
	if err != nil {
		t.Fatal(err)
	}
	if rotated.LastError != nil || rotated.LastErrorAt != nil || rotated.LastUsedAt == nil {
		t.Fatalf("rotation = %+v, want the error cleared and last use kept", rotated)
	}
	// A late failure report for the replaced key must not mark the new one.
	if err := s.MarkModelConnectionFailed(ctx, org, created.ID, created.Version, at.Add(2*time.Second), "Anthropic rejected the key."); err != nil {
		t.Fatal(err)
	}
	if row := onlyConnection(t, s, org); row.LastError != nil {
		t.Fatal("a failure on the old key version marked the rotated key")
	}
}

func onlyConnection(t *testing.T, s *Store, org string) sqlcgen.ListModelConnectionsRow {
	t.Helper()
	rows, err := s.ListModelConnections(context.Background(), org)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	return rows[0]
}
