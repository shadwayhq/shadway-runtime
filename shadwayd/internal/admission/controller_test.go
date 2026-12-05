package admission

import (
	"context"
	"testing"
	"time"
)

// fakeRateStore stands in for Postgres: it returns a scripted outcome per rule
// and records the scopes it was asked about, so a test can assert which scopes
// the controller actually charged and in what order.
type fakeRateStore struct {
	outcome map[string]RateOutcome
	charged []Scope
}

func (f *fakeRateStore) AdmitRate(_ context.Context, ruleID string, scope Scope, _ CompiledRate, _ int64, _ time.Time) (RateOutcome, error) {
	f.charged = append(f.charged, scope)
	if out, ok := f.outcome[ruleID]; ok {
		return out, nil
	}
	return RateOutcome{Admitted: true}, nil
}

func edgeDocs() []PolicyDocument {
	return []PolicyDocument{{
		Layer: LayerPlatform,
		Rules: []PolicyRule{
			{ID: "org_api", Plane: PlaneEdge, Resource: "api", ScopeKind: ScopeOrg,
				Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: LimitOf(100), Period: time.Minute}},
			{ID: "key_api", Plane: PlaneEdge, Resource: "api", ScopeKind: ScopeAPIKey,
				Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: LimitOf(20), Period: time.Minute}},
		},
	}}
}

func edgeReq() Request {
	return Request{
		OrgID: "org_acme", Mode: "test", Plane: PlaneEdge, Resource: "api",
		Scopes: []Scope{{Kind: ScopeOrg, ID: "acme"}, {Kind: ScopeAPIKey, ID: "key_1"}},
		Now:    time.Now(),
	}
}

// A request that clears every scope is admitted, and the controller charges each
// scope that has a rule.
func TestAdmitEdgeAllowChargesEveryScope(t *testing.T) {
	store := &fakeRateStore{outcome: map[string]RateOutcome{}}
	c := NewController(NewStaticProvider(edgeDocs()), store)

	dec, err := c.AdmitEdge(context.Background(), edgeReq())
	if err != nil {
		t.Fatal(err)
	}
	if dec.Verdict != VerdictAllow {
		t.Fatalf("verdict = %s, want allow", dec.Verdict)
	}
	if len(store.charged) != 2 {
		t.Fatalf("charged %d scopes, want 2 (org and key)", len(store.charged))
	}
}

// A single key over its own rate defers the request, and the decision names the
// key rule so the flood is attributable, while the org keeps headroom.
func TestAdmitEdgeKeyFloodDefersOnKeyRule(t *testing.T) {
	retry := time.Now().Add(3 * time.Second)
	store := &fakeRateStore{outcome: map[string]RateOutcome{
		"key_api": {Admitted: false, RetryAt: retry},
	}}
	c := NewController(NewStaticProvider(edgeDocs()), store)

	dec, err := c.AdmitEdge(context.Background(), edgeReq())
	if err != nil {
		t.Fatal(err)
	}
	if dec.Verdict != VerdictDefer {
		t.Fatalf("verdict = %s, want defer", dec.Verdict)
	}
	if dec.Rule != "key_api" {
		t.Errorf("rule = %q, want key_api", dec.Rule)
	}
	if !dec.RetryAt.Equal(retry) {
		t.Errorf("retryAt = %v, want %v", dec.RetryAt, retry)
	}
	if dec.Code != "rate_limited" {
		t.Errorf("code = %q, want rate_limited", dec.Code)
	}
}
