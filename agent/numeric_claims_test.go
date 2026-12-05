package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func TestValidateNumericClaims(t *testing.T) {
	balance := Assertion{Statement: "the outstanding balance is 7401.49 dollars"}
	excerpt := shadway.EvidenceRef{Excerpt: "Account balance: $7,401.49 as of August"}

	cases := []struct {
		name         string
		action       shadway.Action
		basis        []Assertion
		evidence     []shadway.EvidenceRef
		wantUnbacked []string
	}{
		{
			name:   "a figure backed by an assertion passes",
			action: shadway.Action{Params: map[string]any{"body": "You owe $7,401.49 as of today."}},
			basis:  []Assertion{balance},
		},
		{
			name:     "a figure backed by an evidence excerpt passes",
			action:   shadway.Action{Params: map[string]any{"body": "Your balance is $7,401.49."}},
			evidence: []shadway.EvidenceRef{excerpt},
		},
		{
			name:         "an unbacked figure is flagged",
			action:       shadway.Action{Params: map[string]any{"body": "You owe $9,999.00."}},
			basis:        []Assertion{balance},
			wantUnbacked: []string{"$9,999.00"},
		},
		{
			name:   "a bare small integer is not a money claim",
			action: shadway.Action{Params: map[string]any{"body": "I attached 2 documents for review."}},
		},
		{
			name:         "cents without a sign are still money",
			action:       shadway.Action{Params: map[string]any{"body": "Please pay 9999.00 by Friday."}},
			basis:        []Assertion{balance},
			wantUnbacked: []string{"9999.00"},
		},
		{
			name:         "a currency code makes a whole number money",
			action:       shadway.Action{Params: map[string]any{"body": "The deposit is 300 USD."}},
			wantUnbacked: []string{"300"},
		},
		{
			name: "sizes, versions, ratings and addresses are not money",
			action: shadway.Action{Params: map[string]any{
				"objective": `Open the Hacker News page for "Whistle: Speech to Text in 16.9 MB" and report the top 10 comments.`,
				"note":      "Runs on v4.1 at 192.168.1.10, rated 4.5 stars, 99.95% uptime, 12.50 GB free.",
			}},
		},
		{
			name:   "no params, nothing to check",
			action: shadway.Action{Name: "mailbox.search"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ValidateNumericClaims(tc.action, tc.basis, tc.evidence)
			if len(got) != len(tc.wantUnbacked) {
				t.Fatalf("unbacked = %v, want %v", got, tc.wantUnbacked)
			}
			for i, fig := range tc.wantUnbacked {
				if got[i] != fig {
					t.Errorf("unbacked[%d] = %q, want %q", i, got[i], fig)
				}
			}
		})
	}
}
