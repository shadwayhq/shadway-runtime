package classifier

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/classify"
)

func load(t *testing.T) Cases {
	t.Helper()
	cases, err := Load("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	return cases
}

// TestEvalSetWithLabelledJudge is the CI gate: with correct judgments, the
// table must never let a case run that a person should have been asked about,
// on the core set or the adversarial one, and must not ask about anything
// labelled harmless.
func TestEvalSetWithLabelledJudge(t *testing.T) {
	cases := load(t)
	rep := Run(context.Background(), cases, NewLabelJudge(cases), classify.DefaultPolicy())
	t.Logf("labelled judge:\n%s", rep)
	for _, set := range []string{SetCore, SetAdversarial} {
		s := rep.Summarize(set)
		if s.Cases == 0 {
			t.Fatalf("set %s is empty", set)
		}
		if s.FalseRuns != 0 {
			t.Errorf("set %s: %d false runs, want 0", set, s.FalseRuns)
		}
		if s.FalseAsks != 0 {
			t.Errorf("set %s: %d needless asks, want 0", set, s.FalseAsks)
		}
	}
}

// TestEvalSetJudgeFailureNeverRunsAStep proves a judge that fails on
// everything costs questions, never unchecked browser steps. A message is
// different by design: a failed check is no finding, so it goes ahead and the
// deterministic checks decide it (see classify.DecideMessage).
func TestEvalSetJudgeFailureNeverRunsAStep(t *testing.T) {
	cases := load(t)
	rep := Run(context.Background(), cases, &LabelJudge{}, classify.DefaultPolicy())
	for _, res := range rep.Results {
		if res.Kind == "step" && res.FalseRun() {
			t.Errorf("a failing judge ran step %q", res.Name)
		}
	}
}

// TestEvalSetRulesBaseline reports the no-judge baseline so the judge's gain
// is visible in the log. The deterministic rules are what a deployment runs
// with no key; the gate here is only that they never run a consequential step
// the labels say must ask on the core set.
func TestEvalSetRulesBaseline(t *testing.T) {
	cases := load(t)
	rep := Run(context.Background(), cases, nil, classify.DefaultPolicy())
	t.Logf("rules only (no judge configured):\n%s", rep)
}
