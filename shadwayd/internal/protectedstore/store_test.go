package protectedstore

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
)

// These are integration tests against a real Postgres. They self-skip when
// SHADWAYD_TEST_DATABASE_URL is unset. Each test uses fresh random ids so runs
// are independent without deleting append-only rows.

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return newTestStoreWith(t, NewLocalKeyProvider("v1", newTestCipher(t)))
}

func newTestStoreWith(t *testing.T, kp KeyProvider) *Store {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	s, err := NewStore(context.Background(), dsn, kp, func() time.Time { return time.Now().UTC() })
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// seedSubject creates a subject and returns its id and org id.
func seedSubject(t *testing.T, s *Store) (subjectID, orgID string) {
	t.Helper()
	orgID = ids.New("org")
	subj, err := s.CreateSubject(context.Background(), orgID, "person", "Test Person")
	if err != nil {
		t.Fatalf("CreateSubject: %v", err)
	}
	return subj.ID, orgID
}

func TestPutValue_RoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)

	want := []byte("123-45-6789")
	meta, err := s.PutValue(ctx, PutValueParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID,
		SlotKey: "identity.ssn", Kind: protecteddata.KindSSN, Plaintext: want,
	})
	if err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if meta.Version != 1 {
		t.Fatalf("first version = %d, want 1", meta.Version)
	}
	// A value inherits its kind's default posture, not a caller-chosen one.
	if meta.Class != protecteddata.ClassSensitive || meta.Exposure != protecteddata.ExposureExecutionOnly {
		t.Fatalf("policy = %s/%s, want sensitive/execution_only", meta.Class, meta.Exposure)
	}

	got, err := s.openValue(ctx, meta.ID)
	if err != nil {
		t.Fatalf("openValue: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("openValue = %q, want %q", got, want)
	}

	read, err := s.Meta(ctx, meta.ID)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	if read.SlotKey != "identity.ssn" || read.Kind != protecteddata.KindSSN {
		t.Fatalf("meta = %+v, want slot identity.ssn kind ssn", read)
	}
}

// testKMSProvider stands in for Cloud KMS: unlike the local provider, it may
// wrap live-mode keys, which is what a live/test isolation test needs.
type testKMSProvider struct{ cipher *secrets.Cipher }

func (p testKMSProvider) Wrap(_ context.Context, _ string, dek []byte) (WrappedDEK, error) {
	wrapped, err := p.cipher.SealFor("test-kms", dek)
	return WrappedDEK{Provider: "testkms", KEKID: "test", KEKVersion: "v1", Wrapped: wrapped}, err
}

func (p testKMSProvider) Unwrap(_ context.Context, w WrappedDEK) ([]byte, error) {
	return p.cipher.OpenFor("test-kms", w.Wrapped)
}

func TestPutValue_IsolatesLiveAndTestSlots(t *testing.T) {
	s := newTestStoreWith(t, testKMSProvider{cipher: newTestCipher(t)})
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)

	live, err := s.PutValue(ctx, PutValueParams{
		OrgID: orgID, Mode: "live", SubjectID: subjectID,
		SlotKey: "identity.ssn", Kind: protecteddata.KindSSN, Plaintext: []byte("live-secret"),
	})
	if err != nil {
		t.Fatalf("PutValue live: %v", err)
	}
	test, err := s.PutValue(ctx, PutValueParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID,
		SlotKey: "identity.ssn", Kind: protecteddata.KindSSN, Plaintext: []byte("test-secret"),
	})
	if err != nil {
		t.Fatalf("PutValue test: %v", err)
	}
	if live.SlotID == test.SlotID {
		t.Fatal("live and test values shared a slot")
	}
	for _, tc := range []struct {
		mode string
		want string
	}{{"live", live.ID}, {"test", test.ID}} {
		inventory, err := s.ListInventory(ctx, tc.mode, []string{subjectID}, nil, nil, 10)
		if err != nil {
			t.Fatalf("ListInventory %s: %v", tc.mode, err)
		}
		if len(inventory) != 1 || inventory[0].Current.ID != tc.want {
			t.Fatalf("%s inventory = %+v, want only %s", tc.mode, inventory, tc.want)
		}
	}
}

func TestPutValue_SupersedeBumpsVersionAndRepoints(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	put := func(v string) ValueMeta {
		m, err := s.PutValue(ctx, PutValueParams{
			OrgID: orgID, Mode: "test", SubjectID: subjectID,
			SlotKey: "bank.account", Kind: protecteddata.KindAccountNumber, Plaintext: []byte(v),
		})
		if err != nil {
			t.Fatalf("PutValue %q: %v", v, err)
		}
		return m
	}

	v1 := put("1111")
	v2 := put("2222")
	if v2.Version != 2 || v1.SlotID != v2.SlotID {
		t.Fatalf("v1=%+v v2=%+v, want same slot and version 2", v1, v2)
	}

	// The old version is stamped superseded, and the slot's current value is v2.
	old, err := s.Meta(ctx, v1.ID)
	if err != nil {
		t.Fatalf("Meta v1: %v", err)
	}
	if old.SupersededBy != v2.ID {
		t.Fatalf("v1.superseded_by = %q, want %q", old.SupersededBy, v2.ID)
	}
	slots, err := s.ListInventory(ctx, "test", []string{subjectID}, nil, nil, 100)
	if err != nil {
		t.Fatalf("ListInventory: %v", err)
	}
	if len(slots) != 1 || slots[0].Current.ID != v2.ID {
		t.Fatalf("slots = %+v, want one slot pointing at v2 %s", slots, v2.ID)
	}
	// Both versions remain openable: superseding does not erase history.
	got, err := s.openValue(ctx, v1.ID)
	if err != nil || string(got) != "1111" {
		t.Fatalf("openValue v1 = %q, %v; want 1111", got, err)
	}
}

func TestPutValue_SealsDisplay(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	actorID := ids.New("act")
	if err := s.AddMembership(ctx, subjectID, actorID, "owner"); err != nil {
		t.Fatalf("AddMembership: %v", err)
	}

	meta, err := s.PutValue(ctx, PutValueParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID,
		SlotKey: "bank.account", Kind: protecteddata.KindAccountNumber,
		Plaintext: []byte("998877"), Display: []byte("•••• 7788"),
	})
	if err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if !meta.HasDisplay {
		t.Fatal("HasDisplay = false, want true when a display form is stored")
	}
	// The value still opens; the display was sealed alongside it, not instead.
	got, err := s.openValue(ctx, meta.ID)
	if err != nil || string(got) != "998877" {
		t.Fatalf("openValue = %q, %v; want 998877", got, err)
	}
}

func TestDeleteValue_CryptoErases(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	actorID := ids.New("act")
	if err := s.AddMembership(ctx, subjectID, actorID, "owner"); err != nil {
		t.Fatalf("AddMembership: %v", err)
	}

	meta, err := s.PutValue(ctx, PutValueParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID,
		SlotKey: "identity.ssn", Kind: protecteddata.KindSSN, Plaintext: []byte("123-45-6789"),
	})
	if err != nil {
		t.Fatalf("PutValue: %v", err)
	}
	if err := s.DeleteValue(ctx, orgID, "test", meta.ID, actorID); err != nil {
		t.Fatalf("DeleteValue: %v", err)
	}
	// The data key is gone, so the ciphertext can never be opened again.
	if _, err := s.openValue(ctx, meta.ID); err == nil {
		t.Fatal("openValue succeeded after crypto-erase, want failure")
	}
	read, err := s.Meta(ctx, meta.ID)
	if err != nil {
		t.Fatalf("Meta after delete: %v", err)
	}
	if read.DeletedAt.IsZero() {
		t.Fatal("deleted_at not stamped after DeleteValue")
	}
	// Deleting an already-erased value is a no-op, not an error.
	if err := s.DeleteValue(ctx, orgID, "test", meta.ID, actorID); err != nil {
		t.Fatalf("second DeleteValue: %v", err)
	}
}

func TestPutBlob_RoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)

	// Larger than one chunk so the multi-chunk path is exercised.
	want := bytes.Repeat([]byte("insurance-card-scan-"), 40000)
	meta, err := s.PutBlob(ctx, PutBlobParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID,
		SlotKey: "insurance.card", Kind: protecteddata.KindDocument,
		ContentType: "image/jpeg", Plaintext: want,
	})
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if meta.Size != int64(len(want)) {
		t.Fatalf("blob size = %d, want %d", meta.Size, len(want))
	}
	got, err := s.openBlob(ctx, meta.ID)
	if err != nil {
		t.Fatalf("openBlob: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("openBlob returned %d bytes, want %d and equal", len(got), len(want))
	}
}

// TestRoleIsolation proves the boot probe's guarantees against the real roles:
// the app role is denied protected ciphertext, and VerifyIsolation passes for
// the two-role split and fails when both DSNs share a role. It self-skips if the
// restricted roles cannot connect to the test database (a locked-down CI DB), a
// setup limitation rather than an isolation failure.
func TestRoleIsolation(t *testing.T) {
	base := os.Getenv(dbtest.EnvDatabaseURL)
	if base == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	appDSN := roleDSN(t, base, "shadwayd_app")
	protDSN := roleDSN(t, base, "shadwayd_protected")
	if !canConnect(ctx, appDSN) || !canConnect(ctx, protDSN) {
		t.Skip("restricted roles cannot connect to the test database; skipping isolation assertions")
	}

	if err := VerifyIsolation(ctx, appDSN, protDSN); err != nil {
		t.Fatalf("VerifyIsolation with distinct roles: %v", err)
	}
	// Same role for both pools is exactly the misconfiguration the probe exists
	// to catch.
	if err := VerifyIsolation(ctx, appDSN, appDSN); err == nil {
		t.Fatal("VerifyIsolation accepted a shared role, want failure")
	}
}

// roleDSN rewrites base's user and password to role/role, matching how the test
// harness creates the roles (login password '<rolename>').
func roleDSN(t *testing.T, base, role string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse test DSN: %v", err)
	}
	u.User = url.UserPassword(role, role)
	return u.String()
}

func canConnect(ctx context.Context, dsn string) bool {
	u, err := currentUser(ctx, dsn)
	return err == nil && u != ""
}
