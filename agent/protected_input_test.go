package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// The protected input lane's whole point: what reaches the loop is a masked
// reference, never the value. recordProtectedInputs turns the reference the
// resolving service put on the Signal into a principal-backed world fact the
// model may reason over, keyed by slot and provenanced to the alias.
func TestRecordProtectedInputsBacksMaskedFactWithProfile(t *testing.T) {
	t.Parallel()
	var st State
	sig := Signal{Data: map[string]any{"protected": map[string]any{
		"ssn_field": map[string]any{
			"alias": "identity_ssn", "masked": "••••6789", "slot": "identity.ssn",
		},
	}}}
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)

	if err := (&Agent{}).recordProtectedInputs("task-1", &st, sig, 3, now); err != nil {
		t.Fatalf("recordProtectedInputs: %v", err)
	}
	if len(st.World.Claims) != 1 {
		t.Fatalf("claims = %d, want 1", len(st.World.Claims))
	}
	claim := st.World.Claims[0]
	if claim.Key != "protected.identity.ssn" || claim.Value != "••••6789" {
		t.Fatalf("claim = %+v, want the masked ssn keyed by slot", claim)
	}
	if len(claim.Provenance) != 1 ||
		claim.Provenance[0].Kind != shadway.ProvenanceProfile || claim.Provenance[0].Ref != "identity_ssn" {
		t.Fatalf("provenance = %+v, want a single profile ref to the alias", claim.Provenance)
	}
	// The alias is a fact the principal may state back out, so it must be backed.
	if !shadway.IsPrincipalTrusted(claim.Provenance[0]) {
		t.Fatal("a vaulted protected fact is not principal-trusted")
	}

	// A crash replay of the same wake re-adds the same claim idempotently.
	if err := (&Agent{}).recordProtectedInputs("task-1", &st, sig, 3, now); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(st.World.Claims) != 1 {
		t.Fatalf("claims after replay = %d, want still 1", len(st.World.Claims))
	}
}

// A protected reference missing its alias or slot is dropped, not turned into a
// half-formed fact the model could misuse.
func TestRecordProtectedInputsSkipsIncompleteRefs(t *testing.T) {
	t.Parallel()
	var st State
	sig := Signal{Data: map[string]any{"protected": map[string]any{
		"no_alias": map[string]any{"masked": "••••1", "slot": "identity.ssn"},
		"no_slot":  map[string]any{"alias": "x", "masked": "••••2"},
	}}}
	if err := (&Agent{}).recordProtectedInputs("task-1", &st, sig, 0, time.Unix(0, 0)); err != nil {
		t.Fatalf("recordProtectedInputs: %v", err)
	}
	if len(st.World.Claims) != 0 {
		t.Fatalf("claims = %d, want 0 for incomplete refs", len(st.World.Claims))
	}
}

// A protected kind never rides a durable Signal in the clear: IsProtected marks
// exactly the vaulted kinds, so the resolver and the loop agree on which answers
// must be masked.
func TestProtectedInputKinds(t *testing.T) {
	t.Parallel()
	for _, kind := range []InputKind{InputSSN, InputGovID, InputInsuranceID, InputAccountNumber, InputDocument} {
		if !kind.IsProtected() {
			t.Errorf("%q should be protected", kind)
		}
	}
	for _, kind := range []InputKind{InputText, InputCode, InputLink, InputPassword, ""} {
		if kind.IsProtected() {
			t.Errorf("%q should not be protected", kind)
		}
	}
	// The kind strings match the protected-data vocabulary so a service can map
	// one to the other without a translation table.
	if !strings.EqualFold(string(InputSSN), "ssn") || !strings.EqualFold(string(InputInsuranceID), "insurance_member_id") {
		t.Fatal("input kind strings drifted from the protected-data kinds")
	}
}
