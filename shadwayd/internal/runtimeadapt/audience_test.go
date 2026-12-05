package runtimeadapt

import (
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

// TestInferAudience proves audience comes from declared roles, and that a tool
// with no declared roles falls back to the conservative value test: anything
// that parses as an email, phone number, or URL counts, whatever its key.
func TestInferAudience(t *testing.T) {
	recipient := map[string]shadway.ParamRole{"to": shadway.RoleRecipient, "cc": shadway.RoleRecipient, "body": shadway.RoleFreeText}
	cases := []struct {
		name   string
		params map[string]any
		roles  map[string]shadway.ParamRole
		want   []string
	}{
		{"sorted and deduplicated", map[string]any{"to": []any{"b@example.com", "a@example.com", "a@example.com"}}, recipient,
			[]string{"a@example.com", "b@example.com"}},
		{"declared recipient under any key", map[string]any{"destination": "ops"}, map[string]shadway.ParamRole{"destination": shadway.RoleRecipient},
			[]string{"ops"}},
		{"declared non-recipient never audience", map[string]any{"body": "mail bob@example.com", "note": "carol@example.com"},
			map[string]shadway.ParamRole{"body": shadway.RoleFreeText, "note": shadway.RoleRecord}, nil},
		{"recipients and cc joined", map[string]any{"to": []string{"a@example.com"}, "cc": []any{"c@example.com"}, "body": "hi"}, recipient,
			[]string{"a@example.com", "c@example.com"}},
		{"legacy: email-shaped value under an unknown key", map[string]any{"destination": "bob@example.com", "subject": "Hi"}, nil,
			[]string{"bob@example.com"}},
		{"legacy: phone and url values", map[string]any{"number": "+15551234567", "target": "https://example.com/form", "id": "rec_1"}, nil,
			[]string{"+15551234567", "https://example.com/form"}},
		{"legacy: list keeps only destinations", map[string]any{"people": []any{"ann@example.com", "not-an-address"}}, nil,
			[]string{"ann@example.com"}},
		{"legacy: prose containing an address is not an address", map[string]any{"body": "write to bob@example.com"}, nil, nil},
		{"undeclared key in a partly roled tool still falls back", map[string]any{"to": "a@example.com", "extra": "x@example.com"}, recipient,
			[]string{"a@example.com", "x@example.com"}},
		{"legacy key names alone no longer make audience", map[string]any{"recipient": "ops team"}, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inferAudience(tc.params, tc.roles); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("inferAudience = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestToolRoles proves roles are read from the schema's x-role keyword and that
// an unknown role is dropped (treated as undeclared, so conservatively).
func TestToolRoles(t *testing.T) {
	schema := []byte(`{"type":"object","properties":{` +
		`"to":{"type":"array","x-role":"recipient"},` +
		`"body":{"type":"string","x-role":"free_text"},` +
		`"who":{"type":"string","x-role":"audience"},` +
		`"n":{"type":"integer"}}}`)
	got := toolRoles(schema)
	want := map[string]shadway.ParamRole{"to": shadway.RoleRecipient, "body": shadway.RoleFreeText}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("toolRoles = %v, want %v", got, want)
	}
	if toolRoles(nil) != nil || toolRoles([]byte("{")) != nil {
		t.Fatal("toolRoles of an empty or malformed schema must be nil")
	}
}
