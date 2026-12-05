package app

import (
	"context"
	"os"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/emailbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type readinessChannel struct{}

func (readinessChannel) Execute(context.Context, shadway.Execution) (shadway.Result, error) {
	panic("readiness must not execute")
}

func TestCapabilityReadinessWithoutPhoneProvider(t *testing.T) {
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	org := ids.New("org")
	if err := store.CreateOrganization(ctx, org, "Readiness", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	g := &providerGraph{channels: channel.NewRegistry()}
	conv, reader := newPhoneCapabilities(g, store)
	if conv != nil || reader == nil {
		t.Fatal("readiness must exist without phone convergence")
	}
	check := func(want, detail string) {
		t.Helper()
		for _, name := range []string{"email", "email.send"} {
			statuses, err := reader.CapabilityStatuses(ctx, org, "test", "agent", []string{name})
			if err != nil {
				t.Fatal(err)
			}
			got := statuses[name]
			if got.Status != want || (detail != "" && got.Detail != detail) {
				t.Fatalf("%s: %+v, want %s (%s)", name, got, want, detail)
			}
		}
	}
	check("unavailable", "No registered executable action for this capability.")
	if err := service.SyncManagedCapabilities(ctx, store, org, "test", []service.ManagedCapabilitySpec{{Vocabulary: emailbind.Vocabulary(), Activate: emailbind.ManagedActions()}}); err != nil {
		t.Fatal(err)
	}
	check("unavailable", "Capability provider is not configured.")
	if err := g.channels.Bind("email", readinessChannel{}); err != nil {
		t.Fatal(err)
	}
	check("unavailable", "Capability entitlement is not active.")
	if _, err := store.GrantEntitlement(ctx, org, "test", "email", "", nil); err != nil {
		t.Fatal(err)
	}
	check("unavailable", "Capability has no active backing resource.")
	r, err := store.CreateManagedResource(ctx, storage.NewManagedResource{OrgID: org, Mode: "test", ResourceType: "email_sender", Provider: "resend", IdempotencyKey: ids.New("test")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SettleManagedResource(ctx, r.ID, org, "test", storage.ManagedResourceSettlement{Status: storage.ResourceActive}); err != nil {
		t.Fatal(err)
	}
	check("ready", "")
	if _, err := store.SetEntitlementStatus(ctx, org, "test", "email", storage.EntitlementSuspended); err != nil {
		t.Fatal(err)
	}
	check("unavailable", "Capability entitlement is not active.")
}
