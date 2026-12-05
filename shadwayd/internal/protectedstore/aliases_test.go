package protectedstore

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// putSSN stores an SSN value under a slot for a subject and returns its meta.
func putSSN(t *testing.T, s *Store, orgID, subjectID string, slot protecteddata.SlotKey, kind protecteddata.Kind) ValueMeta {
	t.Helper()
	m, err := s.PutValue(context.Background(), PutValueParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID,
		SlotKey: slot, Kind: kind, Plaintext: []byte("123-45-6789"),
	})
	if err != nil {
		t.Fatalf("PutValue %s: %v", slot, err)
	}
	return m
}

func TestSubjectsForActor(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	actorID := ids.New("act")
	if err := s.AddMembership(ctx, subjectID, actorID, "owner"); err != nil {
		t.Fatalf("AddMembership: %v", err)
	}

	got, err := s.SubjectsForActor(ctx, orgID, actorID)
	if err != nil {
		t.Fatalf("SubjectsForActor: %v", err)
	}
	if len(got) != 1 || got[0].ID != subjectID {
		t.Fatalf("subjects = %+v, want just %s", got, subjectID)
	}

	// An actor with no membership sees nothing, and the query is org-scoped.
	none, err := s.SubjectsForActor(ctx, orgID, ids.New("act"))
	if err != nil {
		t.Fatalf("SubjectsForActor (none): %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("unrelated actor saw %d subjects, want 0", len(none))
	}
}

func TestMintAliases_StableAcrossReMintAndSupersede(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	taskID := ids.New("tsk")

	first := putSSN(t, s, orgID, subjectID, "identity.ssn", protecteddata.KindSSN)
	putSSN(t, s, orgID, subjectID, "insurance.aetna.member_id", protecteddata.KindInsuranceMemberID)

	inv, err := s.MintAliases(ctx, orgID, "test", taskID, []string{subjectID})
	if err != nil {
		t.Fatalf("MintAliases: %v", err)
	}
	if len(inv) != 2 {
		t.Fatalf("inventory has %d entries, want 2", len(inv))
	}
	// Aliases read from the slot's tail segments and carry no version or subject.
	byAlias := map[string]AliasRef{}
	for _, r := range inv {
		byAlias[r.Alias] = r
	}
	// Handles read from a slot's last two dotted segments and carry no version.
	if _, ok := byAlias["identity_ssn"]; !ok {
		t.Fatalf("no 'identity_ssn' alias in %v", keys(byAlias))
	}
	if _, ok := byAlias["aetna_member_id"]; !ok {
		t.Fatalf("no 'aetna_member_id' alias in %v", keys(byAlias))
	}

	// A re-mint returns the same handles, and each still resolves to the value the
	// model first saw even after a supersede writes a newer version under the slot.
	putSSN(t, s, orgID, subjectID, "identity.ssn", protecteddata.KindSSN) // version 2
	reInv, err := s.MintAliases(ctx, orgID, "test", taskID, []string{subjectID})
	if err != nil {
		t.Fatalf("MintAliases (re): %v", err)
	}
	for _, r := range reInv {
		if r.Alias == "identity_ssn" && r.ValueID != first.ID {
			t.Fatalf("identity_ssn re-minted to %s, want pinned %s", r.ValueID, first.ID)
		}
	}

	meta, err := s.ResolveAlias(ctx, taskID, "identity_ssn")
	if err != nil {
		t.Fatalf("ResolveAlias: %v", err)
	}
	if meta.ID != first.ID {
		t.Fatalf("ResolveAlias identity_ssn = %s, want %s", meta.ID, first.ID)
	}

	// A handle never minted for the task does not resolve.
	if _, err := s.ResolveAlias(ctx, taskID, "unknown_handle"); err == nil {
		t.Fatal("ResolveAlias of an unminted handle succeeded; want an error")
	}
}

func TestMintAliases_CollidingSlotTailsStayDistinct(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	taskID := ids.New("tsk")

	// Two slots whose last two segments collide must not share a handle.
	putSSN(t, s, orgID, subjectID, "aetna.member_id", protecteddata.KindInsuranceMemberID)
	putSSN(t, s, orgID, subjectID, "dental.aetna.member_id", protecteddata.KindInsuranceMemberID)

	inv, err := s.MintAliases(ctx, orgID, "test", taskID, []string{subjectID})
	if err != nil {
		t.Fatalf("MintAliases: %v", err)
	}
	seen := map[string]bool{}
	for _, r := range inv {
		if seen[r.Alias] {
			t.Fatalf("duplicate alias %q across distinct slots", r.Alias)
		}
		seen[r.Alias] = true
	}
	if len(seen) != 2 {
		t.Fatalf("got %d distinct aliases, want 2", len(seen))
	}
}

func keys(m map[string]AliasRef) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
