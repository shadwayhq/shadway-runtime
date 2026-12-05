package storage

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

// TestResultRef proves an operation-opening result with no Proof (a rule
// hold, an action request) still gives the ledger the ref operation.opened
// requires.
func TestResultRef(t *testing.T) {
	cases := []struct {
		name   string
		result *shadway.Result
		want   string
	}{
		{name: "no result", want: ""},
		{name: "proof wins", result: &shadway.Result{Proof: "phone://call/c1", Operation: &shadway.OperationPlacement{ID: "op_1"}}, want: "phone://call/c1"},
		{name: "operation without proof", result: &shadway.Result{OK: true, Operation: &shadway.OperationPlacement{ID: "op_1"}}, want: "operation://op_1"},
		{name: "neither", result: &shadway.Result{OK: true}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resultRef(tc.result); got != tc.want {
				t.Errorf("resultRef = %q, want %q", got, tc.want)
			}
		})
	}
}
