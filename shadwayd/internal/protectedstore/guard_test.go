package protectedstore

import (
	"context"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

func TestGuard_ShapePatterns(t *testing.T) {
	g := NewGuard(nil)
	ctx := context.Background()

	cases := []struct {
		name    string
		payload string
		blocked bool
	}{
		{"clean text", `{"action":"click","alias":"user_ssn"}`, false},
		{"canary marker", `the code is SHADWAY_CANARY_abc123`, true},
		{"ssn shape", `ssn 123-45-6789 leaked`, true},
		{"visa card passes luhn", `card 4111 1111 1111 1111 here`, true},
		{"long id not luhn", `id 1234567890123456 here`, false},
		{"millisecond timestamp passing luhn", `{"end_timestamp":1791374400003}`, false},
		{"card number as a json number", `{"card":4111111111111111}`, true},
		{"card number in a json string", `{"note":"card 4111-1111-1111-1111"}`, true},
		{"alias only is fine", `pass the alias user_ssn shown in your inventory`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := g.CheckDurable(ctx, "ledger", []byte(tc.payload))
			if tc.blocked && err == nil {
				t.Fatalf("payload %q should be blocked", tc.payload)
			}
			if !tc.blocked && err != nil {
				t.Fatalf("payload %q should pass, got %v", tc.payload, err)
			}
		})
	}
}

func TestGuard_RegisteredValueCaughtAcrossReformatting(t *testing.T) {
	g := NewGuard(nil)
	ctx := context.Background()

	// A materialized secret with no distinctive shape: an insurance member id.
	secret := "W83729104ZK"
	g.Register([]byte(secret))

	// Same value, verbatim and reformatted with separators, is recognized.
	for _, payload := range []string{
		`{"field":"W83729104ZK"}`,
		`member: W8-3729-104-ZK`,
	} {
		if err := g.CheckModelRequest(ctx, []string{payload}); err == nil {
			t.Fatalf("registered secret not caught in %q", payload)
		}
	}
	// An unrelated payload passes.
	if err := g.CheckDurable(ctx, "state", []byte(`{"field":"nothing here"}`)); err != nil {
		t.Fatalf("clean payload blocked: %v", err)
	}
}

func TestGuard_ErrorNeverContainsSecret(t *testing.T) {
	g := NewGuard(nil)
	secret := "W83729104ZK"
	g.Register([]byte(secret))

	err := g.CheckModelCompletion(context.Background(), []string{"echoed " + secret})
	if err == nil {
		t.Fatal("expected the echoed secret to be blocked")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("guard error leaked the secret it caught: %v", err)
	}
}

func TestGuard_ShortValueNotRegistered(t *testing.T) {
	g := NewGuard(nil)
	// A last4 is too short to fingerprint: it would flag ordinary text. It is not
	// registered, so a payload that merely contains those digits passes.
	g.Register([]byte("6789"))
	if err := g.CheckDurable(context.Background(), "ledger", []byte("order 46789 shipped")); err != nil {
		t.Fatalf("short value should not be registered, got %v", err)
	}
}

func TestNopGuard_AdmitsEverything(t *testing.T) {
	g := protecteddata.NopGuard()
	ctx := context.Background()
	if err := g.CheckDurable(ctx, "ledger", []byte("ssn 123-45-6789")); err != nil {
		t.Fatalf("nop guard blocked: %v", err)
	}
	if err := g.CheckModelRequest(ctx, []string{"SHADWAY_CANARY_x"}); err != nil {
		t.Fatalf("nop guard blocked: %v", err)
	}
}

// TestGuard_SanitizeJSONRedactsAndKeepsTheRecord proves a record keeps
// everything but the protected value: a card number in text becomes
// [redacted], and numbers, which are structure, are never read as cards.
func TestGuard_SanitizeJSONRedactsAndKeepsTheRecord(t *testing.T) {
	g := NewGuard(nil)
	in := `{"call_id":"call_1","end_timestamp":1791374400003,"summary":"They read card 4111 1111 1111 1111 aloud.","duration_ms":82000}`
	out, ok := g.SanitizeJSON([]byte(in))
	if !ok {
		t.Fatal("SanitizeJSON refused valid JSON")
	}
	got := string(out)
	for _, want := range []string{`"end_timestamp":1791374400003`, `"summary":"They read card [redacted] aloud."`, `"call_id":"call_1"`, `"duration_ms":82000`} {
		if !strings.Contains(got, want) {
			t.Fatalf("sanitized = %s, want it to contain %s", got, want)
		}
	}
	if err := g.CheckDurable(context.Background(), "ingress_inbox", out); err != nil {
		t.Fatalf("the sanitized record is still refused: %v", err)
	}
	if _, ok := g.SanitizeJSON([]byte("not json")); ok {
		t.Fatal("SanitizeJSON accepted text that isn't JSON")
	}
}

// TestGuard_SanitizeJSONRedactsARegisteredValue proves a value the person gave
// (registered for this job) is dropped from a record's text, token by token.
func TestGuard_SanitizeJSONRedactsARegisteredValue(t *testing.T) {
	g := NewGuard(nil)
	g.Register([]byte("hunter2-orchid"))
	out, ok := g.SanitizeJSON([]byte(`{"note":"the password is hunter2-orchid, keep it"}`))
	if !ok || !strings.Contains(string(out), `"the password is [redacted], keep it"`) {
		t.Fatalf("sanitized = %s", out)
	}
}
