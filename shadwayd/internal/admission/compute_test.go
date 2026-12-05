package admission

import (
	"context"
	"testing"
	"time"
)

func computeDocs() []PolicyDocument {
	return []PolicyDocument{{
		Layer: LayerPlatform,
		Rules: []PolicyRule{{
			ID: "org_inference_rate", Plane: PlaneCompute, Resource: "claude-sonnet-4-5", ScopeKind: ScopeOrg,
			Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: LimitOf(60), Period: time.Minute},
		}},
	}}
}

func computeReq() Request {
	return Request{
		OrgID: "org_acme", Mode: "test", Plane: PlaneCompute, Resource: "claude-sonnet-4-5",
		Scopes: []Scope{{Kind: ScopeOrg, ID: "acme"}}, Now: time.Now(),
	}
}

// A model call under the org's inference rate is admitted; over the rate it defers
// with the retry time, which the driver decorator turns into a retriable backoff.
func TestAdmitComputeDefersOverRate(t *testing.T) {
	retry := time.Now().Add(2 * time.Second)
	store := &fakeRateStore{outcome: map[string]RateOutcome{
		"org_inference_rate": {Admitted: false, RetryAt: retry},
	}}
	c := NewController(NewStaticProvider(computeDocs()), store)

	dec, err := c.AdmitCompute(context.Background(), computeReq())
	if err != nil {
		t.Fatal(err)
	}
	if dec.Verdict != VerdictDefer || dec.Rule != "org_inference_rate" {
		t.Fatalf("decision = %+v, want defer on org_inference_rate", dec)
	}
	if !dec.RetryAt.Equal(retry) {
		t.Errorf("retryAt = %v, want %v", dec.RetryAt, retry)
	}
}

// A call under the rate is admitted, and a resource no compute rule governs is
// admitted unconditionally.
func TestAdmitComputeAllows(t *testing.T) {
	c := NewController(NewStaticProvider(computeDocs()), &fakeRateStore{outcome: map[string]RateOutcome{}})

	if dec, err := c.AdmitCompute(context.Background(), computeReq()); err != nil || dec.Verdict != VerdictAllow {
		t.Fatalf("under-rate: verdict=%s err=%v", dec.Verdict, err)
	}
	ungoverned := computeReq()
	ungoverned.Resource = "some-other-model"
	if dec, err := c.AdmitCompute(context.Background(), ungoverned); err != nil || dec.Verdict != VerdictAllow {
		t.Fatalf("ungoverned model: verdict=%s err=%v", dec.Verdict, err)
	}
}

// Identity round-trips through the context, and internal calls are marked distinctly
// from tenant calls.
func TestComputeIdentityContext(t *testing.T) {
	ctx := context.Background()
	if _, ok := IdentityFrom(ctx); ok {
		t.Fatal("bare context reported an identity")
	}
	if IsInternalCall(ctx) {
		t.Fatal("bare context reported an internal call")
	}

	id := Identity{OrgID: "org_acme", Mode: "live", OperationID: "infer:tsk:3:1", Attempt: 1}
	got, ok := IdentityFrom(WithIdentity(ctx, id))
	if !ok || got != id {
		t.Fatalf("round-trip = %+v ok=%v, want %+v", got, ok, id)
	}
	if !IsInternalCall(WithInternalCall(ctx)) {
		t.Fatal("WithInternalCall did not mark the context")
	}
}
