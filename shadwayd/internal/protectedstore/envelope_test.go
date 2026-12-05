package protectedstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
)

// newTestCipher builds a secrets.Cipher over a fresh random 32-byte key.
func newTestCipher(t *testing.T) *secrets.Cipher {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("read key: %v", err)
	}
	cipher, err := secrets.NewCipher(key)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	return cipher
}

// testAAD is a representative value identity used across the envelope tests.
func testAAD() ValueAAD {
	return ValueAAD{
		Org:       "org_1",
		Mode:      "test",
		SubjectID: "sub_1",
		ValueID:   "prv_1",
		Kind:      protecteddata.KindSSN,
	}
}

func TestSealOpenValue_RoundTrip(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	want := []byte("123-45-6789")

	sealed, err := SealValue(ctx, kp, testAAD(), want)
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}
	got, err := OpenValue(ctx, kp, testAAD(), sealed)
	if err != nil {
		t.Fatalf("OpenValue: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("OpenValue = %q, want %q", got, want)
	}
}

// Rotating the KEK must not require re-encrypting the value: rewrap the data key
// under a new version, then open under the new wrap with the original ciphertext.
func TestRewrapValue_RotatesKEKWithoutReencrypt(t *testing.T) {
	provider := &localProvider{
		current: "v1",
		ring: map[string]*secrets.Cipher{
			"v1": newTestCipher(t),
			"v2": newTestCipher(t),
		},
	}
	ctx := context.Background()
	aad := testAAD()
	want := []byte("top-secret")

	sealed, err := SealValue(ctx, provider, aad, want)
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}
	if sealed.DEK.KEKVersion != "v1" {
		t.Fatalf("sealed under version %q, want v1", sealed.DEK.KEKVersion)
	}

	// Advance the current version and rewrap. Only the wrapped DEK changes.
	provider.current = "v2"
	ciphertextBefore := slices.Clone(sealed.Ciphertext)
	rewrapped, err := RewrapValue(ctx, provider, provider, aad.Mode, sealed.DEK)
	if err != nil {
		t.Fatalf("RewrapValue: %v", err)
	}
	if rewrapped.KEKVersion != "v2" {
		t.Fatalf("rewrapped under version %q, want v2", rewrapped.KEKVersion)
	}
	if !bytes.Equal(sealed.Ciphertext, ciphertextBefore) {
		t.Fatal("rewrap changed the value ciphertext; it must touch only the wrapped key")
	}

	sealed.DEK = rewrapped
	got, err := OpenValue(ctx, provider, aad, sealed)
	if err != nil {
		t.Fatalf("OpenValue after rewrap: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("OpenValue = %q, want %q", got, want)
	}
}

// Every AAD field is authenticated: changing any one on open must fail, since a
// ciphertext moved to another org, mode, subject, value, or kind is not this one.
func TestOpenValue_TamperedAADFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	sealed, err := SealValue(ctx, kp, testAAD(), []byte("secret"))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(a *ValueAAD)
	}{
		{"org", func(a *ValueAAD) { a.Org = "org_2" }},
		{"mode", func(a *ValueAAD) { a.Mode = "live" }},
		{"subject", func(a *ValueAAD) { a.SubjectID = "sub_2" }},
		{"value_id", func(a *ValueAAD) { a.ValueID = "prv_2" }},
		{"kind", func(a *ValueAAD) { a.Kind = protecteddata.KindPassword }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			aad := testAAD()
			tc.mutate(&aad)
			if _, err := OpenValue(ctx, kp, aad, sealed); err == nil {
				t.Fatalf("OpenValue with mutated %s succeeded, want failure", tc.name)
			}
		})
	}
}

// A single flipped ciphertext byte must fail GCM authentication.
func TestOpenValue_TamperedCiphertextFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	sealed, err := SealValue(ctx, kp, testAAD(), []byte("secret"))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}
	sealed.Ciphertext[len(sealed.Ciphertext)-1] ^= 0x01
	if _, err := OpenValue(ctx, kp, testAAD(), sealed); err == nil {
		t.Fatal("OpenValue on tampered ciphertext succeeded, want failure")
	}
}

// The local provider refuses live-mode data. This is the per-value enforcement
// of "no live secret is ever protected by the shared master key".
func TestLocalProvider_RefusesLiveMode(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	_, err := SealValue(context.Background(), kp, ValueAAD{Mode: liveMode, Kind: protecteddata.KindSSN}, []byte("x"))
	if !errors.Is(err, ErrLocalProviderLive) {
		t.Fatalf("SealValue live-mode err = %v, want ErrLocalProviderLive", err)
	}
}

// A DEK wrapped under a version no longer in the keyring cannot be opened. This
// is the failure a botched rotation would surface, caught loudly.
func TestLocalProvider_UnknownVersionFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	sealed, err := SealValue(ctx, kp, testAAD(), []byte("secret"))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}
	// A provider that never knew v1.
	other := NewLocalKeyProvider("v9", newTestCipher(t))
	if _, err := OpenValue(ctx, other, testAAD(), sealed); err == nil {
		t.Fatal("OpenValue with unknown KEK version succeeded, want failure")
	}
}
