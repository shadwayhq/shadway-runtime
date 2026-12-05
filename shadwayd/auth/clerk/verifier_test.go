package clerkauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
	"github.com/go-jose/go-jose/v3/jwt"
)

func testToken(t *testing.T, key *rsa.PrivateKey, party string, organization bool) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{
		"iss": "https://example.clerk.accounts.dev", "sub": "user_1", "sid": "sess_1",
		"azp": party, "v": 2, "iat": time.Now().Add(-time.Minute).Unix(),
		"nbf": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Minute).Unix(),
	}
	if organization {
		claims["o"] = map[string]any{"id": "org_clerk_1", "slg": "acme", "rol": "admin"}
	}
	token, err := jwt.Signed(signer).Claims(claims).CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestVerifierRequiresSignedActiveOrganizationAndAuthorizedParty(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	publicPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	verifier, err := NewVerifier(publicPEM, []string{"https://dashboard.shadway.com"})
	if err != nil {
		t.Fatal(err)
	}

	identity, err := verifier.Verify(context.Background(), testToken(t, key, "https://dashboard.shadway.com", true))
	if err != nil {
		t.Fatal(err)
	}
	if identity.OrganizationID != "org_clerk_1" || identity.UserID != "user_1" || identity.SessionID != "sess_1" || identity.OrganizationRole != "org:admin" {
		t.Fatalf("identity = %+v", identity)
	}

	if _, err := verifier.Verify(context.Background(), testToken(t, key, "", true)); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("missing party accepted: %v", err)
	}
	if _, err := verifier.Verify(context.Background(), testToken(t, key, "https://evil.example", true)); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("wrong party error = %v", err)
	}
	if _, err := verifier.Verify(context.Background(), testToken(t, key, "https://dashboard.shadway.com", false)); !errors.Is(err, ErrOrganizationRequired) {
		t.Fatalf("missing org error = %v", err)
	}
}
