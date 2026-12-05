package service_test

import (
	"context"
	"os"
	"testing"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// managedVocab mirrors the shape of a provider vocabulary: a mutating send action
// and an idempotent read, plus a third action that is cataloged but not activated.
func managedVocab() shadway.Vocabulary {
	return shadway.MustVocabulary(
		shadway.ActionSpec{
			Name: "email.send", Description: "send an email", Effect: shadway.EffectWrite,
			Params: []shadway.ParamSpec{
				{Key: "to", Type: shadway.ParamStringList, Required: true, MaxLen: 32},
				{Key: "subject", Type: shadway.ParamString, Required: true},
				{Key: "body", Type: shadway.ParamString, Required: true},
			},
			Output: []shadway.ParamSpec{{Key: "message_id", Type: shadway.ParamString}},
		},
		shadway.ActionSpec{
			Name: "email.get_delivery", Description: "read delivery status",
			Effect: shadway.EffectRead, Idempotent: true,
			Params: []shadway.ParamSpec{{Key: "message_id", Type: shadway.ParamString, Required: true}},
		},
		shadway.ActionSpec{
			Name: "email.draft", Description: "draft only, not runnable yet", Effect: shadway.EffectWrite,
		},
	)
}

// TestSyncManagedCapabilities proves catalog activation: every action is cataloged
// as a built-in capability, only the activated actions become runnable, and a
// re-run is idempotent.
func TestSyncManagedCapabilities(t *testing.T) {
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Catalog Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}

	specs := []service.ManagedCapabilitySpec{{
		Vocabulary: managedVocab(),
		Activate:   []string{"email.send", "email.get_delivery"},
	}}
	if err := service.SyncManagedCapabilities(ctx, store, orgID, "test", specs); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// The activated actions are runnable and marked built-in.
	for _, name := range []string{"email.send", "email.get_delivery"} {
		got, err := store.GetCapabilityByName(ctx, name, orgID, "test")
		if err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		if !got.BuiltIn {
			t.Fatalf("%s should be built-in", name)
		}
		if got.ExecutionMode != "available" {
			t.Fatalf("%s mode = %q, want available", name, got.ExecutionMode)
		}
	}

	// The un-activated action is cataloged but must NOT be runnable — binding a
	// provider is not enough to run every action it declares.
	draft, err := store.GetCapabilityByName(ctx, "email.draft", orgID, "test")
	if err != nil {
		t.Fatalf("get email.draft: %v", err)
	}
	if draft.ExecutionMode != "unavailable" {
		t.Fatalf("email.draft mode = %q, want unavailable", draft.ExecutionMode)
	}

	// Re-running is idempotent: it neither errors nor changes execution mode.
	if err := service.SyncManagedCapabilities(ctx, store, orgID, "test", specs); err != nil {
		t.Fatalf("re-sync: %v", err)
	}
	again, err := store.GetCapabilityByName(ctx, "email.send", orgID, "test")
	if err != nil || again.ExecutionMode != "available" {
		t.Fatalf("re-sync email.send = %+v err %v", again, err)
	}
}
