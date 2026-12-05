package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// TestLoadCurrentPolicyRoundTrip proves the database path a seeded per-org policy
// takes: an authored document is stored as a revision, pointed at as current, and
// read back and parsed into the same effective rule the resolver will compile. A
// fresh org with no revision reads as "not configured" so the platform defaults
// apply.
func TestLoadCurrentPolicyRoundTrip(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mode := ids.New("org"), "live"

	docs := []admission.PolicyDocument{{
		Layer: admission.LayerPlatform,
		Rules: []admission.PolicyRule{{
			ID: "compute_org", Plane: admission.PlaneCompute, Resource: admission.ResourceAny,
			ScopeKind: admission.ScopeOrg,
			Rate:      &admission.RateRule{Algorithm: admission.AlgorithmGCRA, Rate: admission.LimitOf(42), Period: time.Minute},
		}},
	}}
	raw, err := admission.MarshalPolicy(docs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	policyID := ids.New("polrev")
	if _, err := s.q.InsertPolicyRevision(ctx, sqlcgen.InsertPolicyRevisionParams{
		PolicyID: policyID, OrgID: org, Mode: mode, Epoch: 7, Document: raw,
		CanonicalHash: "h1", Actor: "test",
	}); err != nil {
		t.Fatalf("insert revision: %v", err)
	}
	if err := s.q.SetCurrentPolicy(ctx, sqlcgen.SetCurrentPolicyParams{
		OrgID: org, Mode: mode, Epoch: 7, PolicyID: policyID,
	}); err != nil {
		t.Fatalf("set current: %v", err)
	}

	document, epoch, gotID, found, err := s.LoadCurrentPolicy(ctx, org, mode)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !found || epoch != 7 || gotID != policyID {
		t.Fatalf("load returned found=%v epoch=%d id=%q, want true/7/%s", found, epoch, gotID, policyID)
	}
	parsed, err := admission.UnmarshalPolicy(document)
	if err != nil {
		t.Fatalf("unmarshal loaded document: %v", err)
	}
	if len(parsed) != 1 || len(parsed[0].Rules) != 1 {
		t.Fatalf("parsed document shape wrong: %+v", parsed)
	}
	rule := parsed[0].Rules[0]
	if rule.ID != "compute_org" || rule.Rate == nil {
		t.Fatalf("parsed rule wrong: %+v", rule)
	}
	if v, ok := rule.Rate.Rate.Value(); !ok || v != 42 {
		t.Fatalf("parsed rate wrong: value=%d ok=%v", v, ok)
	}

	if _, _, _, found, err := s.LoadCurrentPolicy(ctx, ids.New("org"), mode); err != nil || found {
		t.Fatalf("a fresh org must read as not configured: found=%v err=%v", found, err)
	}
}
