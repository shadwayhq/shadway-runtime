package sourcecatalog_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

func newStore(t *testing.T) (*storage.Store, dbtest.Tenant) {
	t.Helper()
	pool := dbtest.Pool(t)
	db, err := storage.New(context.Background(), os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	t.Cleanup(db.Close)
	return db, dbtest.SeedTenant(t, pool)
}

func TestEnsureBuiltinsTracksVendorAvailability(t *testing.T) {
	db, tn := newStore(t)
	ctx := context.Background()
	clock := fixedClock{time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)}

	without := sourcecatalog.New(db, clock, sourcecatalog.Options{})
	for range 2 {
		if err := without.EnsureBuiltins(ctx, tn.OrgID, "test"); err != nil {
			t.Fatalf("EnsureBuiltins: %v", err)
		}
	}
	list, err := without.List(ctx, tn.OrgID, "test")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("got %d built-ins, want public_web and human", len(list))
	}
	web, err := without.Get(ctx, tn.OrgID, "test", source.PublicWebInstanceID(tn.OrgID, "test"))
	if err != nil || web.Instance.Status != source.StatusRequiresAction {
		t.Fatalf("public web without a vendor = %v, %v; want requires_action", web.Instance.Status, err)
	}

	with := sourcecatalog.New(db, clock, sourcecatalog.Options{PublicWebAvailable: true})
	web, err = with.Get(ctx, tn.OrgID, "test", web.Instance.ID)
	if err != nil || web.Instance.Status != source.StatusActive {
		t.Fatalf("public web with a vendor = %v, %v; want active", web.Instance.Status, err)
	}

	// An operator's disabled survives the vendor check.
	if _, err := with.Update(ctx, tn.OrgID, "test", web.Instance.ID, sourcecatalog.Update{Status: source.StatusDisabled}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	web, _ = with.Get(ctx, tn.OrgID, "test", web.Instance.ID)
	if web.Instance.Status != source.StatusDisabled {
		t.Errorf("status after disable = %v, want disabled", web.Instance.Status)
	}

	// Enabling a source that needs its connection repaired is refused.
	if _, err := without.Update(ctx, tn.OrgID, "test", web.Instance.ID, sourcecatalog.Update{Status: source.StatusActive}); err != nil {
		t.Fatalf("re-enable a disabled source: %v", err)
	}
	web, _ = without.Get(ctx, tn.OrgID, "test", web.Instance.ID)
	if web.Instance.Status != source.StatusRequiresAction {
		t.Fatalf("status = %v, want requires_action once the vendor is gone", web.Instance.Status)
	}
	_, err = without.Update(ctx, tn.OrgID, "test", web.Instance.ID, sourcecatalog.Update{Status: source.StatusActive})
	if !errors.Is(err, sourcecatalog.ErrRequiresAction) {
		t.Errorf("enable err = %v, want ErrRequiresAction", err)
	}
}

func TestEnsureConnectionAndResolve(t *testing.T) {
	db, tn := newStore(t)
	ctx := context.Background()
	c := sourcecatalog.New(db, fixedClock{time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)}, sourcecatalog.Options{})

	first, err := c.EnsureConnection(ctx, tn.OrgID, "test", source.KindGmail, "mr_1", "alex@example.com")
	if err != nil {
		t.Fatalf("EnsureConnection: %v", err)
	}
	if err := c.MarkRequiresAction(ctx, tn.OrgID, "test", source.KindGmail, "mr_1"); err != nil {
		t.Fatalf("MarkRequiresAction: %v", err)
	}
	again, err := c.EnsureConnection(ctx, tn.OrgID, "test", source.KindGmail, "mr_1", "")
	if err != nil {
		t.Fatalf("EnsureConnection again: %v", err)
	}
	if again.Instance.ID != first.Instance.ID || again.Instance.Status != source.StatusActive || again.Instance.DisplayName != "alex@example.com" {
		t.Errorf("repaired instance = %+v; want the same id, active, name kept", again.Instance)
	}

	byKind, err := c.Resolve(ctx, tn.OrgID, "test", "gmail")
	if err != nil || byKind.Instance.ID != first.Instance.ID {
		t.Errorf("Resolve(gmail) = %v, %v", byKind.Instance.ID, err)
	}
	byID, err := c.Resolve(ctx, tn.OrgID, "test", source.HumanInstanceID(tn.OrgID, "test"))
	if err != nil || byID.Instance.Kind != source.KindHuman {
		t.Errorf("Resolve(human id) = %v, %v", byID.Instance.Kind, err)
	}
	if _, err := c.Resolve(ctx, tn.OrgID, "test", "slack"); !errors.Is(err, sourcecatalog.ErrUnknownSource) {
		t.Errorf("Resolve(slack) err = %v, want ErrUnknownSource", err)
	}

	// A second mailbox makes the kind name ambiguous.
	if _, err := c.EnsureConnection(ctx, tn.OrgID, "test", source.KindGmail, "mr_2", ""); err != nil {
		t.Fatalf("second connection: %v", err)
	}
	if _, err := c.Resolve(ctx, tn.OrgID, "test", "gmail"); !errors.Is(err, sourcecatalog.ErrUnknownSource) {
		t.Errorf("ambiguous Resolve(gmail) err = %v, want ErrUnknownSource", err)
	}
}
