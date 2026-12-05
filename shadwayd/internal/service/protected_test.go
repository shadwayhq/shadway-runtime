package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
)

// fakeVault is an in-memory stand-in for the protected store: enough to prove the
// service resolves or creates a subject and passes captures through.
type fakeVault struct {
	subjects   map[string][]protectedstore.Subject // actor -> subjects
	puts       []protectedstore.PutValueParams
	aliases    []protectedstore.AliasRef
	created    int
	membership int
}

func newFakeVault() *fakeVault {
	return &fakeVault{subjects: map[string][]protectedstore.Subject{}}
}

func (f *fakeVault) SubjectsForActor(_ context.Context, _, actorID string) ([]protectedstore.Subject, error) {
	return f.subjects[actorID], nil
}

func (f *fakeVault) ResolvePersonalSubject(ctx context.Context, orgID, actorID string) (protectedstore.Subject, error) {
	for _, subject := range f.subjects[actorID] {
		if subject.Kind == "person" || subject.Kind == "" {
			return subject, nil
		}
	}
	subject, err := f.CreateSubject(ctx, orgID, "person", "")
	if err == nil {
		err = f.AddMembership(ctx, subject.ID, actorID, "owner")
	}
	return subject, err
}

func (f *fakeVault) CreateSubject(_ context.Context, orgID, kind, _ string) (protectedstore.Subject, error) {
	f.created++
	return protectedstore.Subject{ID: "psub_new", OrgID: orgID, Kind: kind}, nil
}

func (f *fakeVault) AddMembership(_ context.Context, subjectID, actorID, _ string) error {
	f.membership++
	f.subjects[actorID] = append(f.subjects[actorID], protectedstore.Subject{ID: subjectID})
	return nil
}

func (f *fakeVault) PutValue(_ context.Context, p protectedstore.PutValueParams) (protectedstore.ValueMeta, error) {
	f.puts = append(f.puts, p)
	return protectedstore.ValueMeta{ID: "prv_x", SubjectID: p.SubjectID, SlotKey: p.SlotKey.String(), Kind: p.Kind}, nil
}

func (f *fakeVault) MintAliases(_ context.Context, _, _, _ string, _ []string) ([]protectedstore.AliasRef, error) {
	return f.aliases, nil
}
func (f *fakeVault) ListInventory(context.Context, string, []string, *time.Time, *string, int32) ([]protectedstore.SlotMeta, error) {
	return nil, nil
}
func (f *fakeVault) DeleteValue(context.Context, string, string, string, string) error { return nil }
func (f *fakeVault) AddConsentRule(context.Context, protectedstore.AddConsentRuleParams) (protectedstore.ConsentRule, error) {
	return protectedstore.ConsentRule{}, nil
}
func (f *fakeVault) ListConsentRules(context.Context, string, string, []string, *time.Time, *string, int32) ([]protectedstore.ConsentRule, error) {
	return nil, nil
}
func (f *fakeVault) RevokeConsentRule(context.Context, string, string, string, string) error {
	return nil
}
func (f *fakeVault) ListAccessEvents(context.Context, string, string, string, string, *time.Time, *string, int32) ([]protectedstore.AccessEvent, error) {
	return nil, nil
}
func (f *fakeVault) MetaScoped(context.Context, string, string, string, string) (protectedstore.ValueMeta, error) {
	return protectedstore.ValueMeta{}, nil
}

func TestPartitionInputs_SplitsProtectedFromPlainAndVaults(t *testing.T) {
	v := newFakeVault()
	v.aliases = []protectedstore.AliasRef{{Alias: "identity_ssn", SlotKey: "identity.ssn"}}
	a := &Approvals{protected: NewProtected(v, func() time.Time { return time.Unix(0, 0).UTC() })}

	// A code (secret, one-shot) and an SSN (protected, vaulted) in one answer set.
	meta := mustFieldMeta(t, []map[string]string{
		{"name": "otp", "kind": "code"},
		{"name": "ssn", "kind": "ssn", "slot": "identity.ssn"},
	})
	plain, protectedFields, err := a.partitionInputs(meta, map[string]string{
		"otp": "123456", "ssn": "123-45-6789",
	})
	if err != nil {
		t.Fatalf("partitionInputs: %v", err)
	}
	if len(plain) != 1 || plain["otp"] != "123456" {
		t.Fatalf("plain = %v, want just the otp", plain)
	}
	if len(protectedFields) != 1 || protectedFields[0].slot != "identity.ssn" ||
		protectedFields[0].kind != protecteddata.KindSSN || protectedFields[0].value != "123-45-6789" {
		t.Fatalf("protectedFields = %+v", protectedFields)
	}

	// Vaulting the protected field returns a masked alias, files the value, and
	// never echoes the value back.
	vaulted, err := a.protected.VaultInput(
		context.Background(), "org_1", "test", "act_1", "task_1",
		protectedFields[0].slot, protectedFields[0].kind, []byte(protectedFields[0].value),
	)
	if err != nil {
		t.Fatalf("VaultInput: %v", err)
	}
	if vaulted.Alias != "identity_ssn" || vaulted.Slot != "identity.ssn" || vaulted.Masked != "••••6789" {
		t.Fatalf("vaulted = %+v", vaulted)
	}
	if len(v.puts) != 1 || string(v.puts[0].Plaintext) != "123-45-6789" || string(v.puts[0].Display) != "••••6789" {
		t.Fatalf("vault put = %+v, want the ssn plaintext with a masked display", v.puts)
	}
}

func TestPartitionInputs_ProtectedFailsClosed(t *testing.T) {
	ssnField := mustFieldMeta(t, []map[string]string{{"name": "ssn", "kind": "ssn", "slot": "identity.ssn"}})
	cases := []struct {
		name      string
		approvals *Approvals
		meta      []byte
	}{
		{
			// No protected plane: a protected field cannot be stored anywhere.
			name:      "no plane",
			approvals: &Approvals{protected: nil},
			meta:      ssnField,
		},
		{
			// A protected field with no slot has nowhere to file the value.
			name:      "no slot",
			approvals: &Approvals{protected: NewProtected(newFakeVault(), nil)},
			meta:      mustFieldMeta(t, []map[string]string{{"name": "ssn", "kind": "ssn"}}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := tc.approvals.partitionInputs(tc.meta, map[string]string{"ssn": "123-45-6789"}); err == nil {
				t.Fatal("partitionInputs accepted a protected input it could not safely store")
			}
		})
	}
}

func TestMaskValue(t *testing.T) {
	cases := []struct {
		name      string
		kind      protecteddata.Kind
		plaintext string
		want      string
	}{
		{"ssn last four", protecteddata.KindSSN, "123-45-6789", "••••6789"},
		{"short value masked whole", protecteddata.KindAccountNumber, "12", "••••12"},
		{"document is generic", protecteddata.KindDocument, "passport.pdf", "[document on file]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(maskValue(tc.kind, []byte(tc.plaintext))); got != tc.want {
				t.Fatalf("maskValue = %q, want %q", got, tc.want)
			}
		})
	}
}

// mustFieldMeta builds the approval metadata blob the resolver reads to classify
// inputs: the input_fields array the agent wrote at request time, embedded as the
// JSON string value the notifier stores it as.
func mustFieldMeta(t *testing.T, fields []map[string]string) []byte {
	t.Helper()
	inner, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal fields: %v", err)
	}
	outer, err := json.Marshal(map[string]string{"input_fields": string(inner)})
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	return outer
}

func TestProtected_CaptureCreatesSubjectOnceThenReuses(t *testing.T) {
	v := newFakeVault()
	svc := NewProtected(v, func() time.Time { return time.Unix(0, 0).UTC() })
	ctx := context.Background()

	cap := func() {
		if _, err := svc.Capture(ctx, CaptureParams{
			OrgID: "org_1", Mode: "test", ActorID: "act_1",
			Slot: "identity.ssn", Kind: protecteddata.KindSSN, Plaintext: []byte("123-45-6789"),
		}); err != nil {
			t.Fatalf("Capture: %v", err)
		}
	}
	cap()
	cap()

	if v.created != 1 || v.membership != 1 {
		t.Fatalf("subject created %d / membership %d, want exactly 1 each", v.created, v.membership)
	}
	if len(v.puts) != 2 {
		t.Fatalf("puts = %d, want 2", len(v.puts))
	}
	for _, p := range v.puts {
		if p.SubjectID != "psub_new" {
			t.Fatalf("put under subject %q, want the created one", p.SubjectID)
		}
		if !p.ExpiresAt.IsZero() {
			t.Fatal("a durable capture set an expiry")
		}
	}
}

func TestProtected_OnceCaptureSetsExpiry(t *testing.T) {
	v := newFakeVault()
	now := time.Unix(1_700_000_000, 0).UTC()
	svc := NewProtected(v, func() time.Time { return now })

	if _, err := svc.Capture(context.Background(), CaptureParams{
		OrgID: "org_1", Mode: "test", ActorID: "act_1",
		Slot: "auth.otp", Kind: protecteddata.KindOTP, Plaintext: []byte("999111"), Once: true,
	}); err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if len(v.puts) != 1 || v.puts[0].ExpiresAt != now.Add(onceLifetime) {
		t.Fatalf("once capture expiry = %v, want %v", v.puts[0].ExpiresAt, now.Add(onceLifetime))
	}
}

// Nothing card-shaped may enter the vault. This is the boundary that keeps
// Shadway outside the cardholder data environment, so it is asserted on the
// capture path itself rather than on any one caller.
func TestProtected_CaptureRefusesCardholderData(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		display string
		wantErr error
	}{
		{
			name:    "processor reference with a display",
			value:   "pm_1Q0PsIJvEtkwdCNYMSaVuRz6",
			display: "Visa •••• 4242",
		},
		{
			name:    "bare card number",
			value:   "4242424242424242",
			display: "Visa •••• 4242",
			wantErr: ErrCardNumberRefused,
		},
		{
			name:    "card number with separators",
			value:   "4242 4242 4242 4242",
			display: "Visa •••• 4242",
			wantErr: ErrCardNumberRefused,
		},
		{
			name:    "reference without a display",
			value:   "pm_1Q0PsIJvEtkwdCNYMSaVuRz6",
			wantErr: ErrPaymentDisplayRequired,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := newFakeVault()
			svc := NewProtected(v, func() time.Time { return time.Unix(0, 0).UTC() })
			_, err := svc.Capture(context.Background(), CaptureParams{
				OrgID: "org_1", Mode: "test", ActorID: "act_1",
				Slot: "payment.card", Kind: protecteddata.KindPaymentInstrument,
				Plaintext: []byte(tc.value), Display: []byte(tc.display),
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Capture error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil && len(v.puts) != 0 {
				t.Fatal("a refused payment capture still reached the vault")
			}
		})
	}
}

// A card number is only refused for a payment instrument. Another kind may
// legitimately hold a digit string that happens to pass the Luhn check, and
// refusing it would break unrelated captures.
func TestProtected_CardCheckIsScopedToPaymentInstruments(t *testing.T) {
	v := newFakeVault()
	svc := NewProtected(v, func() time.Time { return time.Unix(0, 0).UTC() })

	if _, err := svc.Capture(context.Background(), CaptureParams{
		OrgID: "org_1", Mode: "test", ActorID: "act_1",
		Slot: "utility.account", Kind: protecteddata.KindAccountNumber,
		Plaintext: []byte("4242424242424242"),
	}); err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if len(v.puts) != 1 {
		t.Fatal("an account number that looks card-shaped was refused")
	}
}

// A payment instrument can only come from the payment processor, so the human
// input path must refuse it outright rather than vaulting whatever was typed.
func TestProtected_VaultInputRefusesPaymentInstruments(t *testing.T) {
	v := newFakeVault()
	svc := NewProtected(v, func() time.Time { return time.Unix(0, 0).UTC() })

	_, err := svc.VaultInput(context.Background(), "org_1", "test", "act_1", "tsk_1",
		"payment.card", protecteddata.KindPaymentInstrument, []byte("4242424242424242"))
	if !errors.Is(err, ErrPaymentInstrumentNotEnterable) {
		t.Fatalf("VaultInput error = %v, want %v", err, ErrPaymentInstrumentNotEnterable)
	}
	if len(v.puts) != 0 {
		t.Fatal("a refused payment instrument still reached the vault")
	}
}
