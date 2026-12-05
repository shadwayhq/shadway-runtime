package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

// TestInspectRequestValid pins the one-form rule: a bounded id list or an
// artifact id, never both and never an over-long list.
func TestInspectRequestValid(t *testing.T) {
	cases := []struct {
		name string
		req  InspectRequest
		want bool
	}{
		{"empty is invalid", InspectRequest{}, false},
		{"one id", InspectRequest{EvidenceIDs: []string{"evd_1"}}, true},
		{"max ids", InspectRequest{EvidenceIDs: []string{"a", "b", "c"}}, true},
		{"too many ids", InspectRequest{EvidenceIDs: []string{"a", "b", "c", "d"}}, false},
		{"ids and artifact mixed", InspectRequest{EvidenceIDs: []string{"a"}, ArtifactID: "art_1"}, false},
		{"artifact only", InspectRequest{ArtifactID: "art_1"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.req.Valid(); got != tc.want {
				t.Errorf("Valid() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestInspectExclusive proves an inspection stands alone: any action or any
// steering directive beside it makes it non-exclusive, so the loop runs the
// plan instead of inspecting.
func TestInspectExclusive(t *testing.T) {
	inspect := &InspectRequest{ArtifactID: "art_1"}
	cases := []struct {
		name string
		plan Plan
		want bool
	}{
		{"inspect alone", Plan{Inspect: inspect}, true},
		{"inspect with continue", Plan{Inspect: inspect, Next: Directive{Kind: DirectiveContinue}}, true},
		{"inspect with an action", Plan{Inspect: inspect, Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}}, false},
		{"inspect with a terminal directive", Plan{Inspect: inspect, Next: Directive{Kind: DirectiveDone}}, false},
		{"inspect with sleep", Plan{Inspect: inspect, Next: Directive{Kind: DirectiveSleep}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inspectExclusive(tc.plan); got != tc.want {
				t.Errorf("inspectExclusive() = %v, want %v", got, tc.want)
			}
		})
	}
}
