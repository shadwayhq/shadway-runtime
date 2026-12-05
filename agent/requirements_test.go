package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
)

func TestRequirements(t *testing.T) {
	allow := shadway.Decision{Verdict: shadway.Allow}
	pause := shadway.Decision{Verdict: shadway.Pause}
	cases := []struct {
		name          string
		c             shadway.Consequence
		d             shadway.Decision
		wantMinBasis  int
		wantMinStatus EpistemicStatus
		wantVerify    bool
		wantApproval  bool
		wantMaxClass  artifact.Classification
	}{
		{
			name: "a read requires nothing", c: shadway.Consequence{Level: shadway.ConsequenceNone}, d: allow,
			wantMaxClass: artifact.ClassificationRestricted,
		},
		{
			// A moderate action carries no blanket basis floor — grounding is
			// per-claim (ValidateNumericClaims), not per-transport. Only the
			// classification ceiling applies.
			name: "moderate carries no basis floor, only a classification ceiling", c: shadway.Consequence{Level: shadway.ConsequenceModerate}, d: allow,
			wantMaxClass: artifact.ClassificationConfidential,
		},
		{
			name: "high needs corroborated basis and a verifier", c: shadway.Consequence{Level: shadway.ConsequenceHigh}, d: allow,
			wantMinBasis: 1, wantMinStatus: StatusCorroborated, wantVerify: true, wantMaxClass: artifact.ClassificationInternal,
		},
		{
			name: "critical needs established basis, verifier, and approval", c: shadway.Consequence{Level: shadway.ConsequenceCritical}, d: allow,
			wantMinBasis: 1, wantMinStatus: StatusEstablished, wantVerify: true, wantApproval: true, wantMaxClass: artifact.ClassificationInternal,
		},
		{
			name: "an external commitment tightens the classification ceiling",
			c:    shadway.Consequence{Level: shadway.ConsequenceLow, ExternalCommitment: true}, d: allow,
			wantMaxClass: artifact.ClassificationConfidential,
		},
		{
			name: "a gateway pause requires human approval",
			c:    shadway.Consequence{Level: shadway.ConsequenceModerate}, d: pause,
			wantApproval: true, wantMaxClass: artifact.ClassificationConfidential,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Requirements(tc.c, shadway.Mandate{}, tc.d)
			if got.MinBasis != tc.wantMinBasis {
				t.Errorf("MinBasis = %d, want %d", got.MinBasis, tc.wantMinBasis)
			}
			if got.MinStatus != tc.wantMinStatus {
				t.Errorf("MinStatus = %q, want %q", got.MinStatus, tc.wantMinStatus)
			}
			if got.Verify != tc.wantVerify {
				t.Errorf("Verify = %v, want %v", got.Verify, tc.wantVerify)
			}
			if got.HumanApproval != tc.wantApproval {
				t.Errorf("HumanApproval = %v, want %v", got.HumanApproval, tc.wantApproval)
			}
			if got.MaxClassification != tc.wantMaxClass {
				t.Errorf("MaxClassification = %q, want %q", got.MaxClassification, tc.wantMaxClass)
			}
		})
	}
}
