package signer_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
)

func mustKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	k, err := signer.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return k
}

func sampleMandate() shadway.Mandate {
	return shadway.Mandate{
		ID: "mnd_1", Version: 1, TaskID: "mnd_1",
		Capabilities: []string{"email"},
		Allow:        []shadway.Rule{{ID: "allow-email.send", Action: "email.send"}},
		ExpiresAt:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		OnBoundary:   shadway.BoundaryPause,
	}
}

func TestSignThenVerifyRoundTrips(t *testing.T) {
	s, err := signer.New("k1", map[string]ed25519.PrivateKey{"k1": mustKey(t)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	signed, err := sampleMandate().Sign(s)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if signed.KeyID != "k1" || len(signed.Signature) == 0 {
		t.Fatalf("signed mandate = %+v", signed)
	}
	if err := signed.Verify(s); err != nil {
		t.Errorf("Verify a genuine mandate: %v", err)
	}
}

func TestTamperedMandateFailsVerify(t *testing.T) {
	s, _ := signer.New("k1", map[string]ed25519.PrivateKey{"k1": mustKey(t)})
	signed, _ := sampleMandate().Sign(s)
	// Move the authority cutoff after signing: the signature no longer covers these
	// bytes, so verification must refuse it.
	signed.ExpiresAt = signed.ExpiresAt.AddDate(10, 0, 0)
	if err := signed.Verify(s); err == nil {
		t.Error("a mutated mandate must not verify")
	}
}

func TestUnknownKeyFails(t *testing.T) {
	signing, _ := signer.New("k1", map[string]ed25519.PrivateKey{"k1": mustKey(t)})
	signed, _ := sampleMandate().Sign(signing)

	// A verifier whose ring does not hold k1 cannot trust the signature.
	other, _ := signer.New("k2", map[string]ed25519.PrivateKey{"k2": mustKey(t)})
	if err := signed.Verify(other); err == nil {
		t.Error("a mandate signed by an unknown key must not verify")
	}
}

func TestRotationKeepsOldMandatesVerifiable(t *testing.T) {
	old := mustKey(t)
	// Sign under the old key.
	s1, _ := signer.New("k1", map[string]ed25519.PrivateKey{"k1": old})
	signed, _ := sampleMandate().Sign(s1)

	// Rotate: a new active key, old key retained in the ring for verification.
	s2, _ := signer.New("k2", map[string]ed25519.PrivateKey{"k1": old, "k2": mustKey(t)})
	if err := signed.Verify(s2); err != nil {
		t.Errorf("a mandate signed by a retired-but-retained key must still verify: %v", err)
	}
	// New mandates sign under the active key.
	fresh, _ := sampleMandate().Sign(s2)
	if fresh.KeyID != "k2" {
		t.Errorf("new mandate key id = %q, want the active k2", fresh.KeyID)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := signer.New("k1", nil); err == nil {
		t.Error("empty keyring should fail")
	}
	if _, err := signer.New("missing", map[string]ed25519.PrivateKey{"k1": mustKey(t)}); err == nil {
		t.Error("active key absent from ring should fail")
	}
}

func TestParseSeedStableAcrossCalls(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	encoded := base64.StdEncoding.EncodeToString(seed)
	a, err := signer.ParseSeed(encoded)
	if err != nil {
		t.Fatalf("ParseSeed: %v", err)
	}
	b, _ := signer.ParseSeed(encoded)
	// Same seed → same key, so a mandate signed before a restart verifies after.
	if !a.Equal(b) {
		t.Error("the same seed must reconstruct the same key")
	}
	if _, err := signer.ParseSeed("not base64!!"); err == nil {
		t.Error("bad base64 should fail")
	}
	if _, err := signer.ParseSeed(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Error("wrong-length seed should fail")
	}
}
