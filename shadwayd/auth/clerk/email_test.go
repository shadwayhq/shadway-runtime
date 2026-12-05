package clerkauth

import (
	"errors"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

func TestVerifiedPrimaryEmail(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{"verified primary", `{"primary_email_address_id":"e1","email_addresses":[{"id":"e1","email_address":"Jane@Example.com","verification":{"status":"verified"}}]}`, "jane@example.com"},
		{"unverified primary", `{"primary_email_address_id":"e1","email_addresses":[{"id":"e1","email_address":"jane@example.com","verification":{"status":"unverified"}}]}`, ""},
		{"verified secondary is not primary", `{"primary_email_address_id":"e1","email_addresses":[{"id":"e2","email_address":"jane@example.com","verification":{"status":"verified"}}]}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodeVerifiedPrimaryEmail(strings.NewReader(tt.body))
			if got != tt.want {
				t.Fatalf("got %q", got)
			}
			if tt.want == "" && !errors.Is(err, sessionauth.ErrEmailUnverified) {
				t.Fatalf("err=%v", err)
			}
			if tt.want != "" && err != nil {
				t.Fatal(err)
			}
		})
	}
}
