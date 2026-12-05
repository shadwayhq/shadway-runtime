package secrets

import (
	"bytes"
	"testing"
)

func testKey() []byte { return bytes.Repeat([]byte{0x2a}, masterKeyBytes) }

func TestCipherRoundTrip(t *testing.T) {
	c, err := NewCipher(testKey())
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	plaintext := []byte("whsec_EXAMPLEKEYDONOTUSE00000000000000")

	blob, err := c.Seal(plaintext)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Contains(blob, plaintext) {
		t.Error("ciphertext contains the plaintext")
	}

	got, err := c.Open(blob)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Errorf("Open = %q, want %q", got, plaintext)
	}
}

func TestCipherSealIsNonDeterministic(t *testing.T) {
	c, _ := NewCipher(testKey())
	a, _ := c.Seal([]byte("same"))
	b, _ := c.Seal([]byte("same"))
	// A fresh nonce each time means identical plaintext seals to different bytes,
	// so an attacker cannot even tell two stored secrets are equal.
	if bytes.Equal(a, b) {
		t.Error("sealing the same plaintext twice produced identical bytes")
	}
}

func TestCipherOpenRejectsTampering(t *testing.T) {
	c, _ := NewCipher(testKey())
	blob, _ := c.Seal([]byte("secret"))

	// Flip a bit in the ciphertext; GCM's authentication must reject it rather
	// than return altered plaintext.
	blob[len(blob)-1] ^= 0x01
	if _, err := c.Open(blob); err == nil {
		t.Error("Open accepted a tampered ciphertext")
	}
}

func TestCipherOpenRejectsShortBlob(t *testing.T) {
	c, _ := NewCipher(testKey())
	if _, err := c.Open([]byte{0x00}); err == nil {
		t.Error("Open accepted a blob too short to hold a nonce")
	}
}

func TestNewCipherRejectsWrongKeyLength(t *testing.T) {
	if _, err := NewCipher([]byte("too short")); err == nil {
		t.Error("NewCipher accepted a key that is not 32 bytes")
	}
}

func TestContextCipherBindsPurpose(t *testing.T) {
	c, err := NewCipher(testKey())
	if err != nil {
		t.Fatal(err)
	}
	blob, err := c.SealFor("approval-input:org_a:test:apr_a", []byte("123456"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.OpenFor("approval-input:org_a:test:apr_a", blob)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "123456" {
		t.Fatalf("plaintext = %q, want 123456", got)
	}
	if _, err := c.OpenFor("approval-input:org_b:test:apr_a", blob); err == nil {
		t.Fatal("cross-tenant purpose unexpectedly decrypted")
	}
}

func TestContextCipherRejectsLegacyAndUnknownVersions(t *testing.T) {
	c, err := NewCipher(testKey())
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := c.Seal([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.OpenFor("approval-input:org:test:apr", legacy); err == nil {
		t.Fatal("legacy ciphertext unexpectedly accepted as context-bound")
	}
	if _, err := c.OpenFor("approval-input:org:test:apr", []byte{99}); err == nil {
		t.Fatal("unknown ciphertext version unexpectedly accepted")
	}
}

func TestWebhookSecretShape(t *testing.T) {
	s, err := GenerateWebhookSecret()
	if err != nil {
		t.Fatalf("GenerateWebhookSecret: %v", err)
	}
	// whsec_ prefix plus 32 random bytes as unpadded base64url = 43 characters,
	// comfortably inside the contract's {32,} minimum.
	const prefix = "whsec_"
	if len(s.Token) <= len(prefix) || s.Token[:len(prefix)] != prefix {
		t.Errorf("token = %q, want a whsec_ prefix", s.Token)
	}
	if body := s.Token[len(prefix):]; len(body) < 32 {
		t.Errorf("token body = %d chars, want at least 32", len(body))
	}
	// Two secrets must differ.
	s2, _ := GenerateWebhookSecret()
	if s.Token == s2.Token {
		t.Error("two generated secrets are identical")
	}
}

func TestMACIsStableAndPurposeBound(t *testing.T) {
	c, err := NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	a := c.MAC("decision-link", []byte("apr_1|user_1|email"))
	if !bytes.Equal(a, c.MAC("decision-link", []byte("apr_1|user_1|email"))) {
		t.Fatal("same inputs gave different MACs")
	}
	if bytes.Equal(a, c.MAC("other", []byte("apr_1|user_1|email"))) {
		t.Fatal("purpose did not change the MAC")
	}
	other, _ := NewCipher(bytes.Repeat([]byte{8}, 32))
	if bytes.Equal(a, other.MAC("decision-link", []byte("apr_1|user_1|email"))) {
		t.Fatal("a different master key gave the same MAC")
	}
}
