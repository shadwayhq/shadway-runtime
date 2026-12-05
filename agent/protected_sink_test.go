package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// A blocked disclosure outranks a pending one. No approval can make a sink able
// to protect a value it cannot protect, so the person must see that limit rather
// than an approve prompt that would not help.
func TestProtectedDisclosurePause(t *testing.T) {
	t.Parallel()
	blocked := []shadway.BlockedProtectedDisclosure{{
		ParamKey: "protected_aliases", Alias: "account_password",
		Sink: protecteddata.SinkPhoneCounterparty, Reason: "sink_cannot_project_kind",
	}}
	pending := []shadway.PendingProtectedDisclosure{{ParamKey: "ssn", Alias: "identity_ssn"}}

	cases := []struct {
		name       string
		action     shadway.Action
		wantReason string
		wantPause  bool
	}{
		{name: "no disclosures"},
		{
			name:       "pending only",
			action:     shadway.Action{PendingProtectedDisclosures: pending},
			wantReason: "requirements:protected_disclosure",
			wantPause:  true,
		},
		{
			name:       "blocked only",
			action:     shadway.Action{BlockedProtectedDisclosures: blocked},
			wantReason: "requirements:protected_sink_unsupported",
			wantPause:  true,
		},
		{
			name:       "blocked outranks pending",
			action:     shadway.Action{BlockedProtectedDisclosures: blocked, PendingProtectedDisclosures: pending},
			wantReason: "requirements:protected_sink_unsupported",
			wantPause:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, pause := protectedDisclosurePause(tc.action)
			if pause != tc.wantPause || reason != tc.wantReason {
				t.Fatalf("protectedDisclosurePause = %q, %v; want %q, %v", reason, pause, tc.wantReason, tc.wantPause)
			}
		})
	}
}
