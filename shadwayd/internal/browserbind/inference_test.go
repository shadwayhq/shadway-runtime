package browserbind

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

type capturedInference struct {
	operations []string
	usages     []*shadway.InferenceUsage
	err        error
}

func (c *capturedInference) RecordInference(_ context.Context, _, operationID, _ string, usage *shadway.InferenceUsage) error {
	c.operations = append(c.operations, operationID)
	c.usages = append(c.usages, usage)
	return c.err
}

func TestReasonerMetersProtocolFailuresAndSeparateCalls(t *testing.T) {
	completion := modeldriver.Completion{StopReason: modeldriver.StopEndTurn, Usage: &modeldriver.Usage{InputTokens: 17, OutputTokens: 4}}
	r, _ := scriptedReasoner(t, completion, completion)
	recorder := &capturedInference{}
	r.recorder = recorder
	for step := range 2 {
		run := newRunView("test/m")
		run.OperationID = "browser-op"
		run.StepsTaken = step
		decision, err := r.Decide(context.Background(), decideInput{run: run})
		if err != nil {
			t.Fatal(err)
		}
		if decision.kind != decisionProtocol {
			t.Fatalf("decision = %v, want protocol failure", decision.kind)
		}
	}
	if len(recorder.usages) != 2 || recorder.operations[0] == recorder.operations[1] ||
		!strings.HasPrefix(recorder.operations[0], "browser-op:") || !strings.HasPrefix(recorder.operations[1], "browser-op:") {
		t.Fatalf("physical calls not recorded separately: %v", recorder.operations)
	}
	for _, usage := range recorder.usages {
		if usage.CompletedAt == nil || usage.CompletedAt.IsZero() || usage.InputTokens != 17 || usage.OutputTokens != 4 || usage.Purpose != shadway.InferenceBrowserReasoner {
			t.Fatalf("incomplete usage: %+v", usage)
		}
	}
}

func TestReasonerStopsOnAccountingFailure(t *testing.T) {
	r, _ := scriptedReasoner(t, toolCall("click", map[string]any{"x": 1, "y": 2}))
	recordErr := errors.New("accounting unavailable")
	r.recorder = &capturedInference{err: recordErr}
	_, err := r.Decide(context.Background(), decideInput{run: newRunView("test/m")})
	if !errors.Is(err, recordErr) {
		t.Fatalf("error = %v, want accounting failure", err)
	}
}
