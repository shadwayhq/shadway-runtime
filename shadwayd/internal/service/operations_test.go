package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

// stubNeedAnswerer records whether the answer port was reached, so a test can prove
// an answer was refused before it could fold.
type stubNeedAnswerer struct{ called bool }

func (s *stubNeedAnswerer) AnswerNeed(ctx context.Context, needID string, approve bool, actionDigest string, decision, inputCiphertext []byte) error {
	s.called = true
	return nil
}

// TestAnswerNeedWithoutRuntimeFailsClosed proves a deployment with no operation
// runtime refuses to answer rather than silently dropping the decision.
func TestAnswerNeedWithoutRuntimeFailsClosed(t *testing.T) {
	ops := service.NewOperations(nil, nil, nil)
	_, err := ops.AnswerNeed(context.Background(), "org_1", "test", "ned_1", service.NeedDecision{Approve: true})
	var domainErr *ontology.Error
	if !errors.As(err, &domainErr) || domainErr.Code != ontology.CodeInvalidState {
		t.Fatalf("err = %v, want an invalid_state domain error", err)
	}
}

// TestAnswerNeedRejectsOversizedInput proves an oversized value is rejected before
// it reaches the seal or the answer port, so a caller cannot push an unbounded
// value through.
func TestAnswerNeedRejectsOversizedInput(t *testing.T) {
	answerer := &stubNeedAnswerer{}
	ops := service.NewOperations(nil, nil, answerer)
	_, err := ops.AnswerNeed(context.Background(), "org_1", "test", "ned_1", service.NeedDecision{
		Approve: true, InputValue: strings.Repeat("x", 10_001),
	})
	var domainErr *ontology.Error
	if !errors.As(err, &domainErr) || domainErr.Code != ontology.CodeInvalidParameter || domainErr.Param != "input_value" {
		t.Fatalf("err = %v, want invalid_parameter on input_value", err)
	}
	if answerer.called {
		t.Error("the answer port must not be reached for an invalid input")
	}
}
