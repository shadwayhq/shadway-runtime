package handlers

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestChangeOfSaysWhoMadeIt(t *testing.T) {
	cases := []struct {
		name       string
		change     storage.ActionChange
		viewer     string
		wantMadeBy gen.ActionChangeMadeBy
		wantByYou  bool
	}{
		{name: "the viewer asked", change: storage.ActionChange{CreatedBy: "act_1", CreatedByName: "Ana"}, viewer: "act_1", wantMadeBy: gen.ActionChangeMadeByPerson, wantByYou: true},
		{name: "someone else asked", change: storage.ActionChange{CreatedBy: "act_2", CreatedByName: "Omar"}, viewer: "act_1", wantMadeBy: gen.ActionChangeMadeByPerson},
		{name: "a list has no viewer", change: storage.ActionChange{CreatedBy: "act_1"}, wantMadeBy: gen.ActionChangeMadeByPerson},
		// A job publishes in the name of the person who started it; the
		// change is still the job's, not theirs.
		{name: "a job made it", change: storage.ActionChange{CreatedBy: "act_1", MandateID: "mnd_1"}, viewer: "act_1", wantMadeBy: gen.ActionChangeMadeByJob},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := changeOf(tc.change, tc.viewer)
			if got.MadeBy != tc.wantMadeBy || got.ByYou != tc.wantByYou {
				t.Errorf("made by %s, by you %v; want %s, %v", got.MadeBy, got.ByYou, tc.wantMadeBy, tc.wantByYou)
			}
		})
	}
}

func TestRunsViewLeavesAnUnusedActionEmpty(t *testing.T) {
	if got := runsView(storage.ActionRuns{}); got.LastAt != nil || got.LastMandate != nil || got.LastJobTitle != nil {
		t.Errorf("runs of an unused action = %+v, want no last run", got)
	}
}
