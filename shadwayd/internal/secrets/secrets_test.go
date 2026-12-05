package secrets

import (
	"strings"
	"testing"
)

func TestGenerateEmbedsModeAndHashesToLookup(t *testing.T) {
	for _, mode := range []string{"live", "test"} {
		s, err := Generate(mode)
		if err != nil {
			t.Fatalf("Generate(%q): %v", mode, err)
		}
		if !strings.HasPrefix(s.Token, "sk_"+mode+"_") {
			t.Errorf("token %q missing sk_%s_ prefix", s.Token, mode)
		}
		if !Equal(s.Hash, Hash(s.Token)) {
			t.Error("stored hash does not match Hash(token) — auth lookup would miss")
		}
		if s.Last4 != s.Token[len(s.Token)-4:] {
			t.Errorf("last4 %q is not the token's last four", s.Last4)
		}
	}
}

// Two secrets must never collide, or one caller's key would authenticate as
// another's. This is a smoke test of the entropy, not a statistical proof.
func TestGenerateIsUnique(t *testing.T) {
	seen := make(map[string]bool)
	for range 1000 {
		s, err := Generate("live")
		if err != nil {
			t.Fatal(err)
		}
		if seen[s.Token] {
			t.Fatal("Generate produced a duplicate token")
		}
		seen[s.Token] = true
	}
}

func TestGenerateRejectsUnknownMode(t *testing.T) {
	if _, err := Generate("sim"); err == nil {
		t.Fatal("expected an error for an unknown mode")
	}
}

func TestBearerToken(t *testing.T) {
	cases := map[string]string{
		"Bearer sk_live_abc": "sk_live_abc",
		"bearer sk_live_abc": "sk_live_abc", // scheme is case-insensitive
		"Bearer   sk_x  ":    "sk_x",        // surrounding space trimmed
		"Basic sk_live_abc":  "",            // wrong scheme
		"sk_live_abc":        "",            // no scheme
		"":                   "",
		"Bearer":             "",
	}
	for header, want := range cases {
		if got := BearerToken(header); got != want {
			t.Errorf("BearerToken(%q) = %q, want %q", header, got, want)
		}
	}
}
