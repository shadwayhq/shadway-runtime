package app

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/emailbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestCapabilityGrantFailureCauses(t *testing.T) {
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
	if err := store.CreateOrganization(ctx, org, "Capability diagnostics", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	a := &phoneCapabilities{store: store, channels: channel.NewRegistry()}
	check := func(want service.CapabilityAvailabilityReason) {
		t.Helper()
		for _, name := range []string{"email", "email.send"} {
			err := a.CheckCapabilityGrant(ctx, org, "test", name)
			if want == "" {
				if err != nil {
					t.Fatal(err)
				}
				continue
			}
			var unavailable *service.CapabilityAvailabilityError
			if !errors.As(err, &unavailable) || unavailable.Reason != want {
				t.Fatalf("%s: %v, want %s", name, err, want)
			}
		}
	}
	check(service.CapabilityProviderMissing)
	if err := a.channels.Bind("email", readinessChannel{}); err != nil {
		t.Fatal(err)
	}
	check(service.CapabilityNotEnabled)
	if _, err := store.GrantEntitlement(ctx, org, "test", "email", "", nil); err != nil {
		t.Fatal(err)
	}
	check(service.CapabilityCatalogMissing)
	if err := service.SyncManagedCapabilities(ctx, store, org, "test", []service.ManagedCapabilitySpec{{Vocabulary: emailbind.Vocabulary(), Activate: emailbind.ManagedActions()}}); err != nil {
		t.Fatal(err)
	}
	check("")
	if err := a.CheckCapabilityGrant(ctx, org, "test", "email.typo"); err != nil {
		t.Fatalf("typo must retain normal name validation: %v", err)
	}
	if err := a.CheckCapabilityGrant(ctx, org, "test", "custom.action"); err != nil {
		t.Fatalf("custom action must retain normal catalog validation: %v", err)
	}
	if err := store.SetCapabilityExecutionMode(ctx, org, "test", "email.send", "unavailable"); err != nil {
		t.Fatal(err)
	}
	var unavailable *service.CapabilityAvailabilityError
	if err := a.CheckCapabilityGrant(ctx, org, "test", "email.send"); !errors.As(err, &unavailable) || unavailable.Reason != service.CapabilityActionUnavailable {
		t.Fatalf("disabled action: %v", err)
	}
	if _, err := store.SetEntitlementStatus(ctx, org, "test", "email", storage.EntitlementSuspended); err != nil {
		t.Fatal(err)
	}
	check(service.CapabilityNotEnabled)
	if err := a.CheckCapabilityGrant(ctx, org, "live", "email"); !errors.As(err, &unavailable) || unavailable.Reason != service.CapabilityNotEnabled {
		t.Fatalf("live must not inherit test entitlement: %v", err)
	}
}
