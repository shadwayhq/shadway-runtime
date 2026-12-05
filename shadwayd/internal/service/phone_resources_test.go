package service_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakePhonePool records calls and returns scripted outcomes, so the service's
// pass-through and pagination can be tested without the vendor clients.
type fakePhonePool struct {
	provisioned []storage.PhoneNumber
	provisceErr error
	releaseErr  error
}

func (f *fakePhonePool) ProvisionNumber(_ context.Context, orgID, mode, _, _, _ string, _ int) (storage.PhoneNumber, error) {
	if f.provisceErr != nil {
		return storage.PhoneNumber{}, f.provisceErr
	}
	pn := storage.PhoneNumber{ID: ids.New("pn"), OrgID: orgID, Mode: mode, E164: "+13025550100", AssignmentStatus: storage.PhoneAvailable}
	f.provisioned = append(f.provisioned, pn)
	return pn, nil
}

func (f *fakePhonePool) ReleaseNumber(_ context.Context, _, _, id string) (storage.PhoneNumber, error) {
	if f.releaseErr != nil {
		return storage.PhoneNumber{}, f.releaseErr
	}
	return storage.PhoneNumber{ID: id, AssignmentStatus: storage.PhoneReleased}, nil
}

func phoneResourcesFixture(t *testing.T) (*service.PhoneResources, *fakePhonePool, *storage.Store, string) {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Phone Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	pool := &fakePhonePool{}
	return service.NewPhoneResources(store, pool, 3), pool, store, orgID
}

// TestPhoneResourcesCreateAndList proves create provisions through the pool and a
// subsequent list reads the backing pool rows with the shared cursor pagination.
func TestPhoneResourcesCreateAndList(t *testing.T) {
	svc, pool, store, orgID := phoneResourcesFixture(t)
	ctx := context.Background()

	if _, err := svc.Create(ctx, orgID, "test", "US", "302", ""); err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(pool.provisioned) != 1 {
		t.Fatalf("provisioned %d, want 1", len(pool.provisioned))
	}
	// Seed a couple more pool rows directly so the list has content to page.
	for i := 0; i < 2; i++ {
		res, err := store.CreateManagedResource(ctx, storage.NewManagedResource{
			OrgID: orgID, Mode: "test", ResourceType: "phone_number", Provider: "phone", IdempotencyKey: ids.New("idem"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreatePhoneNumber(ctx, storage.NewPhoneNumber{
			OrgID: orgID, Mode: "test", ResourceID: res.ID, E164: ids.New("num"), AssignmentStatus: storage.PhoneAvailable,
		}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := svc.List(ctx, orgID, "test", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Numbers) != 1 || !page.HasMore || page.NextCursor == "" {
		t.Fatalf("first page = %+v, want one row with more", page)
	}
	next, err := svc.List(ctx, orgID, "test", 10, page.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Numbers) == 0 {
		t.Fatal("second page should resume after the cursor")
	}
}

// TestPhoneResourcesReleaseInUse proves the service surfaces the pool's in-use
// refusal unchanged, so the handler can map it to a 409.
func TestPhoneResourcesReleaseInUse(t *testing.T) {
	svc, pool, _, orgID := phoneResourcesFixture(t)
	pool.releaseErr = errors.New("phonebind: phone number is in use")

	_, err := svc.Release(context.Background(), orgID, "test", "pn_x")
	if err == nil {
		t.Fatal("expected the in-use refusal to surface")
	}
}

// TestPhoneResourcesGetNotFound proves an unknown id surfaces storage.ErrNotFound
// for the handler to map to a 404.
func TestPhoneResourcesGetNotFound(t *testing.T) {
	svc, _, _, orgID := phoneResourcesFixture(t)
	_, err := svc.Get(context.Background(), orgID, "test", "pn_missing")
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("get unknown = %v, want ErrNotFound", err)
	}
}
