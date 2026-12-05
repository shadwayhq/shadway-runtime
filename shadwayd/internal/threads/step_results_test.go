package threads

import (
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
)

// TestStepResults proves a finished job's narration gets each closed step's
// result, the same results its details show, and skips steps with none.
func TestStepResults(t *testing.T) {
	heard, time := "He said he can hear fine.", "6 PM tomorrow."
	job := &gen.ThreadJob{Items: []gen.ThreadJobItem{
		{Title: "Confirm he can hear clearly", Summary: &heard},
		{Title: "Get a follow-up time", Summary: &time},
		{Title: "Not reached"},
	}}
	want := []string{
		`Step "Confirm he can hear clearly": He said he can hear fine.`,
		`Step "Get a follow-up time": 6 PM tomorrow.`,
	}
	if got := stepResults(job); !reflect.DeepEqual(got, want) {
		t.Fatalf("stepResults = %q, want %q", got, want)
	}
}
