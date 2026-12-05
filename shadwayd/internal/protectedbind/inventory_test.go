package protectedbind

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeScope struct {
	scope storage.TaskMandate
	err   error
}

func (f fakeScope) LoadMandateForTask(context.Context, string) (storage.TaskMandate, error) {
	return f.scope, f.err
}

type fakeSource struct {
	subjects   []protectedstore.Subject
	refs       []protectedstore.AliasRef
	gotOrg     string
	gotMode    string
	gotSubject []string
}

func (f *fakeSource) SubjectsForActor(_ context.Context, orgID, _ string) ([]protectedstore.Subject, error) {
	f.gotOrg = orgID
	return f.subjects, nil
}

func (f *fakeSource) MintAliases(_ context.Context, orgID, mode, _ string, subjectIDs []string) ([]protectedstore.AliasRef, error) {
	f.gotOrg, f.gotMode, f.gotSubject = orgID, mode, subjectIDs
	return f.refs, nil
}

func TestInventory_MapsMaskedRefs(t *testing.T) {
	verified := time.Now().UTC()
	src := &fakeSource{
		subjects: []protectedstore.Subject{{ID: "psub_1"}, {ID: "psub_2"}},
		refs: []protectedstore.AliasRef{{
			Alias: "identity_ssn", ValueID: "prv_secret", Kind: protecteddata.KindSSN,
			Exposure: protecteddata.ExposureExecutionOnly, VerifiedAt: verified,
		}},
	}
	inv := NewInventory(
		fakeScope{scope: storage.TaskMandate{OrgID: "org_1", Mode: "test"}},
		src,
	)

	refs, err := inv.Inventory(context.Background(), "tsk_1", "act_1")
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("got %d refs, want 1", len(refs))
	}
	// The masked ref carries the handle and metadata, never the value id.
	got := refs[0]
	if got.Alias != "identity_ssn" || got.Kind != "ssn" || got.Exposure != "execution_only" {
		t.Fatalf("ref = %+v, want the masked ssn handle", got)
	}
	// Scope and subjects were threaded through to the store.
	if src.gotOrg != "org_1" || src.gotMode != "test" {
		t.Fatalf("store called with org=%q mode=%q, want org_1/test", src.gotOrg, src.gotMode)
	}
	if len(src.gotSubject) != 2 {
		t.Fatalf("minted over %d subjects, want 2", len(src.gotSubject))
	}
}

func TestInventory_NoSubjectsIsEmptyNotError(t *testing.T) {
	inv := NewInventory(
		fakeScope{scope: storage.TaskMandate{OrgID: "org_1", Mode: "live"}},
		&fakeSource{subjects: nil},
	)
	refs, err := inv.Inventory(context.Background(), "tsk_1", "act_1")
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("got %d refs for a principal with no subjects, want 0", len(refs))
	}
}

func TestInventory_UnknownTaskIsEmpty(t *testing.T) {
	inv := NewInventory(
		fakeScope{err: storage.ErrNotFound},
		&fakeSource{},
	)
	refs, err := inv.Inventory(context.Background(), "tsk_missing", "act_1")
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if refs != nil {
		t.Fatalf("got %v for an unknown task, want nil", refs)
	}
}

func TestInventory_ScopeErrorPropagates(t *testing.T) {
	inv := NewInventory(
		fakeScope{err: errors.New("db down")},
		&fakeSource{},
	)
	if _, err := inv.Inventory(context.Background(), "tsk_1", "act_1"); err == nil {
		t.Fatal("a scope load failure was swallowed; want an error")
	}
}
