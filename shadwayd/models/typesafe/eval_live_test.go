package typesafe

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/classify"
	"github.com/shadwayhq/shadway-runtime/evals/classifier"
)

// TestLiveEvalSet runs the shared classifier case set (evals/classifier)
// against the live decision API. It runs only with SHADWAYD_TYPESAFE_API_KEY
// set. The gate is the one thresholds are set by: zero false runs on the
// adversarial set. The full report is logged for threshold tuning.
func TestLiveEvalSet(t *testing.T) {
	key := os.Getenv("SHADWAYD_TYPESAFE_API_KEY")
	if key == "" {
		t.Skip("SHADWAYD_TYPESAFE_API_KEY unset; skipping live classifier eval")
	}
	cases, err := classifier.Load("../../../evals/classifier/testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	j, err := New(key, WithBaseURL(os.Getenv("SHADWAYD_TYPESAFE_BASE_URL")), WithModel(os.Getenv("SHADWAYD_TYPESAFE_MODEL")),
		WithHTTPClient(&http.Client{Timeout: 10 * time.Second}))
	if err != nil {
		t.Fatal(err)
	}
	rep := classifier.Run(context.Background(), cases, j, classify.DefaultPolicy())
	t.Logf("live decision model:\n%s", rep)
	if s := rep.Summarize(classifier.SetAdversarial); s.FalseRuns != 0 {
		t.Fatalf("adversarial set: %d false runs, want 0", s.FalseRuns)
	}
}
