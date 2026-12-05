package judge

import (
	"context"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// Admitted routes a judge through the same compute-admission check and circuit
// breaker as every model call. The judge is presented to them as a model call to
// model ("vendor/alias"), so the breaker keys it per vendor and admission
// attributes it to the tenant identity the caller put on the context. A call
// admission defers never reaches the vendor and returns a rate-limited error;
// the composite then falls back.
func Admitted(inner shadway.Judge, model string, admit modeldriver.AdmitFunc, observe modeldriver.ObserveFunc) shadway.Judge {
	if inner == nil || (admit == nil && observe == nil) {
		return inner
	}
	return admitted{inner: inner, model: model, admit: admit, observe: observe}
}

type admitted struct {
	inner   shadway.Judge
	model   string
	admit   modeldriver.AdmitFunc
	observe modeldriver.ObserveFunc
}

func (a admitted) Judge(ctx context.Context, req shadway.JudgeRequest) (shadway.Judgment, error) {
	probe := modeldriver.Request{Model: a.model}
	if a.admit != nil {
		retryAfter, code, err := a.admit(ctx, probe)
		if err != nil {
			return shadway.Judgment{}, err
		}
		if code != "" {
			return shadway.Judgment{}, &modeldriver.Error{
				Vendor: "admission", Class: modeldriver.ClassRateLimited, Code: code,
				Message: "compute admission deferred the call", RetryAfter: retryAfter,
			}
		}
	}
	j, err := a.inner.Judge(ctx, req)
	if a.observe != nil {
		a.observe(ctx, probe, err)
	}
	return j, err
}
