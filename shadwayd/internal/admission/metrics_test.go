package admission

import "testing"

// A nil meter is the disabled state: every method is a safe no-op and a snapshot is
// empty, so a deployment that wires no meter needs no enabled check.
func TestMeterNilIsNoOp(t *testing.T) {
	var m *Meter
	m.Verdict(PlaneEdge, VerdictAllow)
	m.Breaker("anthropic", "", true)
	if snap := m.Snapshot(); len(snap.Verdicts) != 0 || len(snap.Breakers) != 0 {
		t.Fatalf("nil meter snapshot = %+v, want empty", snap)
	}
}

// Verdicts tally per plane and per verdict so distinct outcomes stay
// distinguishable, and the snapshot is ordered for stable dumps.
func TestMeterVerdictCounts(t *testing.T) {
	m := NewMeter()
	m.Verdict(PlaneEdge, VerdictAllow)
	m.Verdict(PlaneEdge, VerdictAllow)
	m.Verdict(PlaneEdge, VerdictDeny)
	m.Verdict(PlaneEffect, VerdictDefer)

	snap := m.Snapshot()
	got := map[verdictKey]uint64{}
	for _, v := range snap.Verdicts {
		got[verdictKey{plane: v.Plane, verdict: v.Verdict}] = v.Count
	}
	if got[verdictKey{PlaneEdge, VerdictAllow}] != 2 {
		t.Fatalf("edge allow = %d, want 2", got[verdictKey{PlaneEdge, VerdictAllow}])
	}
	if got[verdictKey{PlaneEdge, VerdictDeny}] != 1 {
		t.Fatalf("edge deny = %d, want 1", got[verdictKey{PlaneEdge, VerdictDeny}])
	}
	if got[verdictKey{PlaneEffect, VerdictDefer}] != 1 {
		t.Fatalf("effect defer = %d, want 1", got[verdictKey{PlaneEffect, VerdictDefer}])
	}

	// Planes are ordered ascending, so a dump reads consistently across snapshots.
	for i := 1; i < len(snap.Verdicts); i++ {
		if snap.Verdicts[i-1].Plane > snap.Verdicts[i].Plane {
			t.Fatalf("verdicts not ordered by plane: %+v", snap.Verdicts)
		}
	}
}

// The breaker gauge reflects the latest state per credential pool, not a count of
// transitions, so a pool that opens then closes reads as closed.
func TestMeterBreakerState(t *testing.T) {
	m := NewMeter()
	m.Breaker("anthropic", "", true)
	m.Breaker("openai", "byok:acme", true)
	m.Breaker("anthropic", "", false) // recovered

	states := map[breakerKey]bool{}
	for _, b := range m.Snapshot().Breakers {
		states[breakerKey{provider: b.Provider, account: b.Account}] = b.Open
	}
	if states[breakerKey{provider: "anthropic"}] {
		t.Fatal("anthropic breaker should read closed after recovery")
	}
	if !states[breakerKey{provider: "openai", account: "byok:acme"}] {
		t.Fatal("openai byok breaker should read open")
	}
}
