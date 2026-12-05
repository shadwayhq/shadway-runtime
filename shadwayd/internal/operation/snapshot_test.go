package operation

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestSnapshotObserved proves the parent hears an operation only observed
// when it completed with an outcome its driver marked so, and never from a
// failed run or an unmarked outcome.
func TestSnapshotObserved(t *testing.T) {
	cases := []struct {
		name    string
		status  string
		outcome string
		want    bool
	}{
		{name: "completed and marked", status: storage.OpCompleted, outcome: `{"summary":"x","observed":true}`, want: true},
		{name: "completed and unmarked", status: storage.OpCompleted, outcome: `{"summary":"x"}`},
		{name: "failed though marked", status: storage.OpFailed, outcome: `{"observed":true}`},
		{name: "not json", status: storage.OpCompleted, outcome: `observed`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := snapshotOf(storage.Operation{ID: "op_1", Status: tc.status, Outcome: []byte(tc.outcome)})
			if snap.Observed != tc.want {
				t.Fatalf("observed = %t, want %t", snap.Observed, tc.want)
			}
		})
	}
}
