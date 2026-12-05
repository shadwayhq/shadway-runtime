package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func TestValidatePrincipalClaims(t *testing.T) {
	t.Parallel()

	reply := func(body string) shadway.Action {
		return shadway.Action{
			Name:     "mailbox.reply",
			Audience: []string{"alex@brightline.example"},
			Params:   map[string]any{"body": body},
		}
	}
	trustedClaim := func(value string) Claim {
		return Claim{
			ID: "c1", Key: "principal.phone", Value: value,
			Provenance: []shadway.ProvenanceRef{{Kind: shadway.ProvenanceUserInput, Ref: "in_1"}},
		}
	}
	untrustedClaim := func(value string) Claim {
		return Claim{
			ID: "c1", Key: "counterparty.phone", Value: value,
			Provenance: []shadway.ProvenanceRef{{Kind: "evidence", Ref: "ev_1"}},
		}
	}

	cases := []struct {
		name      string
		action    shadway.Action
		task      Task
		claims    []Claim
		wantUnbkd bool
	}{
		{
			name:      "the PHONE case: an unsourced number escalates",
			action:    reply("The best number to reach me at is +1 (555) 123-4567."),
			wantUnbkd: true,
		},
		{
			name:   "a number the user wrote in the mandate is backed",
			action: reply("Reach me at +1 (555) 123-4567."),
			task:   Task{Goal: "Coordinate the call; my number is 555-123-4567."},
		},
		{
			name:   "a number from a user_input claim is backed",
			action: reply("My number is +1 (555) 123-4567."),
			claims: []Claim{trustedClaim("+1 555 123 4567")},
		},
		{
			name:      "the counterparty's own number echoed back is NOT backed",
			action:    reply("My number is +1 (555) 123-4567."),
			claims:    []Claim{untrustedClaim("+1 555 123 4567")},
			wantUnbkd: true,
		},
		{
			name:   "an internal action asserts nothing outward",
			action: shadway.Action{Name: "mailbox.read_thread", Params: map[string]any{"body": "call +1 (555) 123-4567"}},
		},
		{
			name:   "a message with no contact detail is clean",
			action: reply("Sounds good, Monday works for me."),
		},
		{
			name:      "an unsourced street address escalates",
			action:    reply("Ship it to 1600 Pennsylvania Avenue."),
			wantUnbkd: true,
		},
		{
			name:   "a street address the user gave is backed",
			action: reply("Ship it to 1600 Pennsylvania Avenue."),
			task:   Task{Goal: "Return the package to 1600 Pennsylvania Avenue."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := &State{World: WorldState{Claims: tc.claims}}
			got := ValidatePrincipalClaims(tc.action, state, tc.task)
			if tc.wantUnbkd && len(got) == 0 {
				t.Errorf("ValidatePrincipalClaims() = none, want an unbacked detail")
			}
			if !tc.wantUnbkd && len(got) != 0 {
				t.Errorf("ValidatePrincipalClaims() = %v, want none", got)
			}
		})
	}
}
