package runtimeadapt

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"
)

// agentStateWithEvidence builds a state whose staging holds one evidence ref of
// the given classification, for the boundary computation tests.
func agentStateWithEvidence(class artifact.Classification, audience []string) agent.State {
	return agent.State{Staging: agent.EpistemicStaging{
		Evidence: []shadway.EvidenceRef{{Security: artifact.SourceSecurity{Classification: class, Audience: audience}}},
	}}
}

// TestInferenceSecurityLabelTaintsOnlyRestricted proves only restricted context
// produces a tainting label; anything less sensitive is public, so it joins as a
// no-op and never denies an ordinary send.
func TestInferenceSecurityLabelTaintsOnlyRestricted(t *testing.T) {
	restricted := inferenceSecurityLabel(shadway.InferenceSecurity{
		Classification: artifact.ClassificationRestricted, Audience: []string{"example.gov"},
	})
	if restricted.Confidentiality != shadway.ConfidentialityRestricted {
		t.Errorf("restricted classification = %q, want restricted", restricted.Confidentiality)
	}
	if len(restricted.Readers) != 1 || restricted.Readers[0] != "example.gov" {
		t.Errorf("readers = %v, want [example.gov]", restricted.Readers)
	}
	for _, c := range []artifact.Classification{
		artifact.ClassificationPublic, artifact.ClassificationInternal, artifact.ClassificationConfidential, "",
	} {
		if got := inferenceSecurityLabel(shadway.InferenceSecurity{Classification: c}); got.Confidentiality != shadway.ConfidentialityPublic {
			t.Errorf("classification %q = %q, want public (no taint)", c, got.Confidentiality)
		}
	}
}

// TestRestrictedTaintDeniesExternalSend proves the whole point of the taint: an
// action influenced by restricted context is denied when sent to a party outside
// the readers, and allowed when the recipient is an allowed reader.
func TestRestrictedTaintDeniesExternalSend(t *testing.T) {
	inference := inferenceSecurityLabel(shadway.InferenceSecurity{
		Classification: artifact.ClassificationRestricted, Audience: []string{"example.gov"},
	})
	// A param label tainted by the inference, as the ActionResolver would join it.
	tainted := shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}.
		Join(inference)

	send := func(recipient string) (shadway.SecurityDisposition, string) {
		return shadway.EvaluateActionSecurity(shadway.Action{
			Effect:      shadway.EffectWrite,
			Audience:    []string{recipient},
			ParamLabels: map[string]shadway.SecurityLabel{"body": tainted.Normalized()},
		})
	}

	if disp, reason := send("outsider@example.com"); disp != shadway.SecurityDeny || reason != "security:confidentiality" {
		t.Errorf("send to outsider = %s/%s, want deny/security:confidentiality", disp, reason)
	}
	if disp, _ := send("example.gov"); disp != shadway.SecurityClear {
		t.Errorf("send to an allowed reader = %s, want clear", disp)
	}
}

// TestInferenceSecurityOfRaisesOnRestrictedStaging proves the compiler's
// boundary computation: restricted staged evidence marks the inference
// restricted and carries its readers, while non-restricted staging leaves it
// public.
func TestInferenceSecurityOfRaisesOnRestrictedStaging(t *testing.T) {
	restricted := agentStateWithEvidence(artifact.ClassificationRestricted, []string{"example.gov"})
	got := inferenceSecurityOf(restricted)
	if got.Classification != artifact.ClassificationRestricted {
		t.Errorf("classification = %q, want restricted", got.Classification)
	}
	if len(got.Audience) != 1 || got.Audience[0] != "example.gov" {
		t.Errorf("audience = %v, want [example.gov]", got.Audience)
	}

	internal := agentStateWithEvidence(artifact.ClassificationInternal, nil)
	if got := inferenceSecurityOf(internal); got.Classification != "" {
		t.Errorf("internal staging classification = %q, want empty (public)", got.Classification)
	}
}
