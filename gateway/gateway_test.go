package gateway_test

import (
	"math"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/gateway"
)

// A fixed reference time keeps these cases deterministic — the gateway takes
// `now` as an argument precisely so tests never touch the real clock.
var (
	ref     = time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	future  = ref.Add(time.Hour)
	past    = ref.Add(-time.Hour)
	cancel  = shadway.Action{Name: "cancel_subscription"}
	spend10 = shadway.Action{Name: "accept_offer", Params: map[string]any{"amount_minor": float64(1000)}}
)

// fp lifts a literal to the pointer form [shadway.Constraint] bounds use.
func fp(v float64) *float64 { return &v }

// phoneCall is a namespaced action for the per-capability temporal cases.
var phoneCall = shadway.Action{Name: "phone.call"}

// allowPhone narrows a mandate to the phone capability with a single allow for
// phone.call — the setup every temporal/rate case shares.
func allowPhone(m *shadway.Mandate) {
	m.Capabilities = []string{"phone"}
	m.Allow = []shadway.Rule{{ID: "a-call", Action: "phone.call"}}
}

func TestSpendAccountingRejectsUnsafeNumbers(t *testing.T) {
	t.Parallel()
	m := base()
	m.Allow[1].SpendBearing = true
	cases := map[string]any{
		"negative":          float64(-1),
		"fractional":        1.5,
		"nan":               math.NaN(),
		"positive infinity": math.Inf(1),
		"inexact integer":   float64(1 << 53),
		"int64 overflow":    float64(math.MaxInt64),
	}
	for name, amount := range cases {
		t.Run(name, func(t *testing.T) {
			a := shadway.Action{Name: "accept_offer", Params: map[string]any{"amount_minor": amount}}
			got := gateway.Evaluate(m, a, gateway.State{}, ref)
			if got.Verdict != shadway.Deny || got.Reason != "invalid_spend" {
				t.Fatalf("Evaluate = %+v, want invalid_spend denial", got)
			}
		})
	}
}

func TestSpendThresholdCannotOverflow(t *testing.T) {
	t.Parallel()
	m := base()
	m.Allow[1].SpendBearing = true
	m.Limits.MaxSpendMinor = math.MaxInt64
	a := shadway.Action{Name: "accept_offer", Params: map[string]any{"amount_minor": int64(10)}}
	got := gateway.Evaluate(m, a, gateway.State{SpentMinor: math.MaxInt64 - 5}, ref)
	if got.Verdict != shadway.Pause || got.Reason != "limit_exceeded:spend" {
		t.Fatalf("Evaluate = %+v, want overflow-safe spend boundary", got)
	}
}

func TestNonSpendingActionDoesNotRetriggerSpendBoundary(t *testing.T) {
	t.Parallel()
	m := base()
	got := gateway.Evaluate(m, cancel, gateway.State{SpentMinor: m.Limits.MaxSpendMinor + 1}, ref)
	if got.Verdict != shadway.Allow {
		t.Fatalf("non-spending action = %+v, want allow", got)
	}
}

func TestTemporalDenialIncludesRetryTime(t *testing.T) {
	t.Parallel()
	m := base()
	allowPhone(&m)
	m.Limits.PerCapability = []shadway.CapabilityLimit{{
		Capability: "phone",
		Quiet: &shadway.QuietHours{
			StartMinute: 9 * 60,
			EndMinute:   17 * 60,
			TimeZone:    "America/New_York",
		},
	}}
	now := time.Date(2026, 8, 10, 12, 30, 0, 0, time.UTC) // 08:30 EDT
	got := gateway.Evaluate(m, phoneCall, gateway.State{}, now)
	want := time.Date(2026, 8, 10, 13, 0, 0, 0, time.UTC)
	if got.Reason != "outside_quiet_hours" || !got.RetryAt.Equal(want) {
		t.Fatalf("Evaluate = %+v, want retry at %s", got, want)
	}
}

func TestCapabilityLifetimeCountIsIndependentOfRateHistory(t *testing.T) {
	t.Parallel()
	m := base()
	allowPhone(&m)
	m.Limits.PerCapability = []shadway.CapabilityLimit{{Capability: "phone", MaxActions: 2}}
	st := gateway.State{CapabilityActionCounts: map[string]int{"phone": 2}}
	got := gateway.Evaluate(m, phoneCall, st, ref)
	if got.Reason != "limit_exceeded:capability_actions" {
		t.Fatalf("Evaluate = %+v, want capability lifetime denial", got)
	}
}

func TestCorruptNegativeStateFailsClosed(t *testing.T) {
	t.Parallel()
	got := gateway.Evaluate(base(), cancel, gateway.State{SpentMinor: -1}, ref)
	if got.Verdict != shadway.Deny || got.Reason != "invalid_state" {
		t.Fatalf("Evaluate = %+v, want invalid_state denial", got)
	}
}

// TestExactParamsAcceptCompositeJSONWithoutPanicking closes the interface-
// equality trap: maps and slices are valid JSON-shaped params but are not Go-
// comparable. Matching them must be exact and panic-free; a mismatch simply
// fails closed as no matching allow.
func TestExactParamsAcceptCompositeJSONWithoutPanicking(t *testing.T) {
	t.Parallel()
	m := base()
	m.Allow = []shadway.Rule{{
		ID:     "allow-batch",
		Action: "batch.submit",
		Params: map[string]any{
			"recipients": []any{"a@example.com", "b@example.com"},
			"options":    map[string]any{"urgent": true},
		},
	}}

	matching := shadway.Action{Name: "batch.submit", Params: map[string]any{
		"recipients": []any{"a@example.com", "b@example.com"},
		"options":    map[string]any{"urgent": true},
	}}
	if got := gateway.Evaluate(m, matching, gateway.State{}, ref); got.Verdict != shadway.Allow {
		t.Fatalf("matching composite params = %+v, want allow", got)
	}

	nonmatching := matching
	nonmatching.Params = map[string]any{
		"recipients": []any{"a@example.com"},
		"options":    map[string]any{"urgent": true},
	}
	if got := gateway.Evaluate(m, nonmatching, gateway.State{}, ref); got.Verdict != shadway.Deny || got.Reason != "no_matching_allow" {
		t.Fatalf("non-matching composite params = %+v, want fail-closed denial", got)
	}
}

func TestRateRetryTimeAccountsForOverfullLegacyState(t *testing.T) {
	t.Parallel()
	m := base()
	allowPhone(&m)
	m.Limits.PerCapability = []shadway.CapabilityLimit{{Capability: "phone", MaxPerWindow: 2, Window: time.Hour}}
	st := gateway.State{CapabilityActions: map[string][]time.Time{"phone": {
		ref.Add(-10 * time.Minute),
		ref.Add(-50 * time.Minute),
		ref.Add(-30 * time.Minute),
	}}}
	got := gateway.Evaluate(m, phoneCall, st, ref)
	// Three active entries with a max of two means two entries must age out;
	// the second-oldest expires 30 minutes from now.
	want := ref.Add(30 * time.Minute)
	if got.Reason != "rate_limited" || !got.RetryAt.Equal(want) {
		t.Fatalf("Evaluate = %+v, want retry at %s", got, want)
	}
}

// allowPhoneQuiet is allowPhone plus a quiet-hours window [start, end) in
// minutes-of-day, for the quiet-hours cases.
func allowPhoneQuiet(start, end int) func(*shadway.Mandate) {
	return func(m *shadway.Mandate) {
		allowPhone(m)
		m.Limits.PerCapability = []shadway.CapabilityLimit{
			{Capability: "phone", Quiet: &shadway.QuietHours{StartMinute: start, EndMinute: end, TimeZone: "UTC"}},
		}
	}
}

// base is a permissive-but-bounded mandate the individual cases narrow.
func base() shadway.Mandate {
	return shadway.Mandate{
		Version:   3,
		ExpiresAt: future,
		Allow: []shadway.Rule{
			{ID: "allow-cancel", Action: "cancel_subscription"},
			{ID: "allow-offer", Action: "accept_offer"},
		},
		Limits:     shadway.Limits{MaxSpendMinor: 1500, MaxActions: 5},
		OnBoundary: shadway.BoundaryPause,
	}
}

func TestEvaluate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*shadway.Mandate)
		action shadway.Action
		state  gateway.State
		// now overrides the evaluation time for the temporal cases; zero uses ref.
		now    time.Time
		want   shadway.Verdict
		reason string
	}{
		{
			name:   "expired mandate authorizes nothing",
			mutate: func(m *shadway.Mandate) { m.ExpiresAt = past },
			action: cancel,
			want:   shadway.Deny, reason: "mandate_expired",
		},
		{
			name:   "explicit deny overrides a matching allow",
			mutate: func(m *shadway.Mandate) { m.Deny = []shadway.Rule{{ID: "no-cancel", Action: "cancel_subscription"}} },
			action: cancel,
			want:   shadway.Deny, reason: "matched_deny",
		},
		{
			name:   "unlisted action is default-denied",
			action: shadway.Action{Name: "delete_account"},
			want:   shadway.Deny, reason: "no_matching_allow",
		},
		{
			// A prohibition outranks a matching allow — the whole point of the layer.
			name:   "prohibition denies an otherwise-allowed action",
			mutate: func(m *shadway.Mandate) { m.Prohibitions = []string{"cancel_subscription"} },
			action: cancel,
			want:   shadway.Deny, reason: "matched_prohibition",
		},
		{
			// Defense-in-depth: even a wildcard allow (empty Action matches any name)
			// cannot leak a prohibited action.
			name: "prohibition beats a wildcard allow",
			mutate: func(m *shadway.Mandate) {
				m.Allow = []shadway.Rule{{ID: "allow-any", Action: ""}}
				m.Prohibitions = []string{"change_password"}
			},
			action: shadway.Action{Name: "change_password"},
			want:   shadway.Deny, reason: "matched_prohibition",
		},
		{
			// A prohibition bans the action in every form — params are ignored, unlike
			// a Deny rule which can be param-scoped.
			name:   "prohibition ignores params",
			mutate: func(m *shadway.Mandate) { m.Prohibitions = []string{"accept_offer"} },
			action: spend10,
			want:   shadway.Deny, reason: "matched_prohibition",
		},
		{
			// A blank entry must forbid nothing, or it would silently ban everything.
			name:   "empty prohibition entry matches nothing",
			mutate: func(m *shadway.Mandate) { m.Prohibitions = []string{""} },
			action: cancel,
			want:   shadway.Allow, reason: "allowed",
		},
		{
			// Capability scoping is structural: the namespace was never granted, so
			// the matching allow rule for the name is never even consulted.
			name: "scoped mandate denies an action outside its capabilities",
			mutate: func(m *shadway.Mandate) {
				m.Capabilities = []string{"browser"}
				m.Allow = append(m.Allow, shadway.Rule{ID: "allow-send", Action: "email.send"})
			},
			action: shadway.Action{Name: "email.send"},
			want:   shadway.Deny, reason: "no_capability",
		},
		{
			// Under a scoped mandate an un-namespaced action belongs to no capability
			// and is denied — silence is not a grant.
			name:   "scoped mandate denies an un-namespaced action",
			mutate: func(m *shadway.Mandate) { m.Capabilities = []string{"browser"} },
			action: cancel,
			want:   shadway.Deny, reason: "no_capability",
		},
		{
			name: "scoped mandate allows an action inside its capabilities",
			mutate: func(m *shadway.Mandate) {
				m.Capabilities = []string{"browser"}
				m.Allow = []shadway.Rule{{ID: "allow-start", Action: "browser.start_run"}}
			},
			action: shadway.Action{Name: "browser.start_run"},
			want:   shadway.Allow, reason: "allowed",
		},
		{
			// The capability gate opens the world; the rules still govern within it.
			name: "capability grants the namespace but rules still default-deny",
			mutate: func(m *shadway.Mandate) {
				m.Capabilities = []string{"browser"}
				m.Allow = []shadway.Rule{{ID: "allow-start", Action: "browser.start_run"}}
			},
			action: shadway.Action{Name: "browser.wipe_profile"},
			want:   shadway.Deny, reason: "no_matching_allow",
		},
		{
			name:   "action-count cap is a hard deny",
			action: cancel,
			state:  gateway.State{ActionCount: 5},
			want:   shadway.Deny, reason: "limit_exceeded:actions",
		},
		{
			name:   "spend over cap pauses for a human when OnBoundary=Pause",
			action: spend10,
			state:  gateway.State{SpentMinor: 1000}, // 1000+1000 > 1500
			want:   shadway.Pause, reason: "limit_exceeded:spend",
		},
		{
			name:   "spend over cap hard-denies when OnBoundary=Reject",
			mutate: func(m *shadway.Mandate) { m.OnBoundary = shadway.BoundaryReject },
			action: spend10,
			state:  gateway.State{SpentMinor: 1000},
			want:   shadway.Deny, reason: "limit_exceeded:spend",
		},
		{
			name:   "spend within cap is allowed",
			action: spend10,
			state:  gateway.State{SpentMinor: 400}, // 400+1000 <= 1500
			want:   shadway.Allow, reason: "allowed",
		},
		{
			name:   "clean allow",
			action: cancel,
			want:   shadway.Allow, reason: "allowed",
		},
		{
			// The 1.1 hole, closed: with the rule marked spend-bearing, omitting
			// amount_minor no longer reads as zero spend — the model cannot choose
			// whether the cap applies by withholding the param.
			name:   "spend-bearing allow denies an omitted amount",
			mutate: func(m *shadway.Mandate) { m.Allow[1].SpendBearing = true },
			action: shadway.Action{Name: "accept_offer"},
			want:   shadway.Deny, reason: "undeclared_spend",
		},
		{
			// A non-numeric amount is no declaration at all — same hole, string-shaped.
			name:   "spend-bearing allow denies a non-numeric amount",
			mutate: func(m *shadway.Mandate) { m.Allow[1].SpendBearing = true },
			action: shadway.Action{Name: "accept_offer", Params: map[string]any{"amount_minor": "1000"}},
			want:   shadway.Deny, reason: "invalid_spend",
		},
		{
			name:   "spend-bearing allow with a declared amount under cap is allowed",
			mutate: func(m *shadway.Mandate) { m.Allow[1].SpendBearing = true },
			action: spend10,
			want:   shadway.Allow, reason: "allowed",
		},
		{
			// Declaring the spend satisfies the structural check; being over the cap
			// remains the boundary judgment it always was.
			name:   "spend-bearing allow with a declared amount over cap still routes to boundary",
			mutate: func(m *shadway.Mandate) { m.Allow[1].SpendBearing = true },
			action: spend10,
			state:  gateway.State{SpentMinor: 1000},
			want:   shadway.Pause, reason: "limit_exceeded:spend",
		},
		{
			// Rules not marked spend-bearing keep today's semantics: a missing amount
			// is zero spend, governed by allow/deny like any other action.
			name:   "non-spend-bearing rule is unaffected by an omitted amount",
			action: shadway.Action{Name: "accept_offer"},
			want:   shadway.Allow, reason: "allowed",
		},
		{
			name: "constraint range satisfied allows",
			mutate: func(m *shadway.Mandate) {
				m.Allow[1].Constraints = []shadway.Constraint{{Key: "amount_minor", Min: fp(500), Max: fp(1200)}}
			},
			action: spend10, // 1000
			want:   shadway.Allow, reason: "allowed",
		},
		{
			// A value outside the bound means the rule never matched — default deny,
			// not a distinct reason: the mandate simply granted nothing for it.
			name: "constraint below min fails the match",
			mutate: func(m *shadway.Mandate) {
				m.Allow[1].Constraints = []shadway.Constraint{{Key: "amount_minor", Min: fp(1500)}}
			},
			action: spend10,
			want:   shadway.Deny, reason: "no_matching_allow",
		},
		{
			name: "constraint above max fails the match",
			mutate: func(m *shadway.Mandate) {
				m.Allow[1].Constraints = []shadway.Constraint{{Key: "amount_minor", Max: fp(900)}}
			},
			action: spend10,
			want:   shadway.Deny, reason: "no_matching_allow",
		},
		{
			// Fail-closed, consistent with undeclared_spend: the model cannot slip
			// past a bound by omitting the param the bound governs.
			name: "constraint on a missing param never matches",
			mutate: func(m *shadway.Mandate) {
				m.Allow[1].Constraints = []shadway.Constraint{{Key: "destination", OneOf: []any{"approved"}}}
			},
			action: spend10,
			want:   shadway.Deny, reason: "no_matching_allow",
		},
		{
			// A numeric bound cannot judge a non-numeric value; refusing to match is
			// the only safe reading.
			name: "numeric constraint rejects a non-numeric param",
			mutate: func(m *shadway.Mandate) {
				m.Allow[1].Constraints = []shadway.Constraint{{Key: "amount_minor", Max: fp(2000)}}
			},
			action: shadway.Action{Name: "accept_offer", Params: map[string]any{"amount_minor": "1000"}},
			want:   shadway.Deny, reason: "no_matching_allow",
		},
		{
			name: "one_of admits a listed value",
			mutate: func(m *shadway.Mandate) {
				m.Allow[1].Constraints = []shadway.Constraint{{Key: "destination", OneOf: []any{"warehouse-a", "warehouse-b"}}}
			},
			action: shadway.Action{Name: "accept_offer", Params: map[string]any{"destination": "warehouse-b"}},
			want:   shadway.Allow, reason: "allowed",
		},
		{
			name: "one_of rejects an unlisted value",
			mutate: func(m *shadway.Mandate) {
				m.Allow[1].Constraints = []shadway.Constraint{{Key: "destination", OneOf: []any{"warehouse-a", "warehouse-b"}}}
			},
			action: shadway.Action{Name: "accept_offer", Params: map[string]any{"destination": "warehouse-c"}},
			want:   shadway.Deny, reason: "no_matching_allow",
		},
		{
			// Constraints ride Rule, so a deny can be value-scoped too: forbid only
			// the offers above a threshold while the allow still covers the rest.
			name: "constraint scopes a deny rule",
			mutate: func(m *shadway.Mandate) {
				m.Deny = []shadway.Rule{{ID: "no-big-offers", Action: "accept_offer", Constraints: []shadway.Constraint{{Key: "amount_minor", Min: fp(900)}}}}
			},
			action: spend10,
			want:   shadway.Deny, reason: "matched_deny",
		},
		{
			// An operator-less constraint still demands the param exist — presence is
			// the minimum every constraint asserts.
			name: "operator-less constraint requires presence",
			mutate: func(m *shadway.Mandate) {
				m.Allow[1].Constraints = []shadway.Constraint{{Key: "amount_minor"}}
			},
			action: shadway.Action{Name: "accept_offer"},
			want:   shadway.Deny, reason: "no_matching_allow",
		},

		// --- Phase 5: per-capability temporal ceilings ---
		{
			// Business-hours window 09:00–17:00; ref is 12:00, inside it.
			name:   "action inside quiet-hours window is allowed",
			mutate: allowPhoneQuiet(540, 1020),
			action: phoneCall,
			want:   shadway.Allow, reason: "allowed",
		},
		{
			// Same window, but 02:00 is outside it — a hard deny, so the planner
			// reschedules rather than a human being asked to bless an off-hours call.
			name:   "action outside quiet-hours window is denied",
			mutate: allowPhoneQuiet(540, 1020),
			action: phoneCall,
			now:    time.Date(2026, 8, 10, 2, 0, 0, 0, time.UTC),
			want:   shadway.Deny, reason: "outside_quiet_hours",
		},
		{
			// A window that wraps past midnight (22:00–06:00) admits 02:00.
			name:   "wrapped quiet-hours window admits the small hours",
			mutate: allowPhoneQuiet(1320, 360),
			action: phoneCall,
			now:    time.Date(2026, 8, 10, 2, 0, 0, 0, time.UTC),
			want:   shadway.Allow, reason: "allowed",
		},
		{
			name: "per-capability action cap is a hard deny",
			mutate: func(m *shadway.Mandate) {
				allowPhone(m)
				m.Limits.PerCapability = []shadway.CapabilityLimit{{Capability: "phone", MaxActions: 2}}
			},
			action: phoneCall,
			state:  gateway.State{CapabilityActions: map[string][]time.Time{"phone": {past, past}}},
			want:   shadway.Deny, reason: "limit_exceeded:capability_actions",
		},
		{
			name: "rate limit denies when the window is full",
			mutate: func(m *shadway.Mandate) {
				allowPhone(m)
				m.Limits.PerCapability = []shadway.CapabilityLimit{{Capability: "phone", MaxPerWindow: 2, Window: 24 * time.Hour}}
			},
			action: phoneCall,
			// Two prior calls within the last 24h fills the window.
			state: gateway.State{CapabilityActions: map[string][]time.Time{"phone": {ref.Add(-time.Hour), ref.Add(-2 * time.Hour)}}},
			want:  shadway.Deny, reason: "rate_limited",
		},
		{
			name: "rate limit ignores actions older than the window",
			mutate: func(m *shadway.Mandate) {
				allowPhone(m)
				m.Limits.PerCapability = []shadway.CapabilityLimit{{Capability: "phone", MaxPerWindow: 2, Window: 24 * time.Hour}}
			},
			action: phoneCall,
			// The same two calls, but 48h ago — aged out of the 24h window.
			state: gateway.State{CapabilityActions: map[string][]time.Time{"phone": {ref.Add(-48 * time.Hour), ref.Add(-49 * time.Hour)}}},
			want:  shadway.Allow, reason: "allowed",
		},
		{
			// A per-capability limit for phone does not touch an email action.
			name: "per-capability limit is scoped to its own capability",
			mutate: func(m *shadway.Mandate) {
				m.Capabilities = []string{"email", "phone"}
				m.Allow = []shadway.Rule{{ID: "a-send", Action: "email.send"}}
				m.Limits.PerCapability = []shadway.CapabilityLimit{{Capability: "phone", MaxActions: 0, Quiet: &shadway.QuietHours{StartMinute: 1320, EndMinute: 1321, TimeZone: "UTC"}}}
			},
			action: shadway.Action{Name: "email.send"},
			want:   shadway.Allow, reason: "allowed",
		},

		// --- Phase 5: escalation ---
		{
			// 1000 spend clears the hard cap (1500) but crosses the soft escalation
			// threshold (500) — Pause for a human, not a silent allow.
			name:   "spend over the soft threshold escalates to a pause",
			mutate: func(m *shadway.Mandate) { m.Escalation = shadway.Escalation{SpendAboveMinor: 500} },
			action: spend10,
			want:   shadway.Pause, reason: "escalate:spend_threshold",
		},
		{
			name:   "spend under the soft threshold is a clean allow",
			mutate: func(m *shadway.Mandate) { m.Escalation = shadway.Escalation{SpendAboveMinor: 2000} },
			action: spend10,
			want:   shadway.Allow, reason: "allowed",
		},
		{
			name:   "a failure run at the threshold escalates the next action",
			mutate: func(m *shadway.Mandate) { m.Escalation = shadway.Escalation{ConsecutiveFailures: 3} },
			action: cancel,
			state:  gateway.State{ConsecutiveFailures: 3},
			want:   shadway.Pause, reason: "escalate:consecutive_failures",
		},
		{
			// The point of the "regardless" clause: an escalation Pauses even under a
			// Reject boundary, because its purpose is to put a human in the loop.
			name: "escalation pauses even when OnBoundary is Reject",
			mutate: func(m *shadway.Mandate) {
				m.OnBoundary = shadway.BoundaryReject
				m.Escalation = shadway.Escalation{SpendAboveMinor: 500}
			},
			action: spend10,
			want:   shadway.Pause, reason: "escalate:spend_threshold",
		},
		{
			// A routine action the mandate names as approval-required pauses: the
			// principal delegated it, but only with a human on each instance.
			name: "an action the mandate requires approval for pauses",
			mutate: func(m *shadway.Mandate) {
				m.Escalation = shadway.Escalation{RequireApproval: []string{"cancel_subscription"}}
			},
			action: cancel,
			want:   shadway.Pause, reason: "escalate:approval_required",
		},
		{
			// The list is exact: an action it does not name is untouched by it.
			name: "approval requirement is scoped to the named action",
			mutate: func(m *shadway.Mandate) {
				m.Escalation = shadway.Escalation{RequireApproval: []string{"cancel_subscription"}}
			},
			action: spend10,
			want:   shadway.Allow, reason: "allowed",
		},
		{
			// Authority order is preserved: an approval requirement on an action the
			// mandate prohibits never turns the prohibition into a question.
			name: "prohibition outranks an approval requirement",
			mutate: func(m *shadway.Mandate) {
				m.Prohibitions = []string{"cancel_subscription"}
				m.Escalation = shadway.Escalation{RequireApproval: []string{"cancel_subscription"}}
			},
			action: cancel,
			want:   shadway.Deny, reason: "matched_prohibition",
		},
		{
			// A signed run rule lifts the approval requirement for the actions
			// it covers.
			name: "a run rule lifts the approval requirement",
			mutate: func(m *shadway.Mandate) {
				m.Escalation = shadway.Escalation{
					RequireApproval: []string{"cancel_subscription"},
					Autonomy:        []shadway.AutonomyRule{{ID: "r", Effect: shadway.AutonomyRun, Action: "cancel_subscription"}},
				}
			},
			action: cancel,
			want:   shadway.Allow, reason: "allowed",
		},
		{
			// A run rule never lifts the spend escalation.
			name: "a run rule does not lift the spend threshold",
			mutate: func(m *shadway.Mandate) {
				m.Escalation = shadway.Escalation{
					SpendAboveMinor: 500,
					Autonomy:        []shadway.AutonomyRule{{ID: "r", Effect: shadway.AutonomyRun, Action: spend10.Name}},
				}
			},
			action: spend10,
			want:   shadway.Pause, reason: "escalate:spend_threshold",
		},
		{
			// Ask wins over run.
			name: "an ask rule pauses even under a run rule",
			mutate: func(m *shadway.Mandate) {
				m.Escalation = shadway.Escalation{Autonomy: []shadway.AutonomyRule{
					{ID: "run", Effect: shadway.AutonomyRun, Action: "cancel_subscription"},
					{ID: "ask", Effect: shadway.AutonomyAsk, Action: "cancel_subscription"},
				}}
			},
			action: cancel,
			want:   shadway.Pause, reason: "escalate:autonomy_rule",
		},
		{
			// An ask rule never turns a denial into a question.
			name: "prohibition outranks an ask rule",
			mutate: func(m *shadway.Mandate) {
				m.Prohibitions = []string{"cancel_subscription"}
				m.Escalation = shadway.Escalation{Autonomy: []shadway.AutonomyRule{{ID: "ask", Effect: shadway.AutonomyAsk, Action: "cancel_subscription"}}}
			},
			action: cancel,
			want:   shadway.Deny, reason: "matched_prohibition",
		},
		{
			name: "approval requirement pauses even when OnBoundary is Reject",
			mutate: func(m *shadway.Mandate) {
				m.OnBoundary = shadway.BoundaryReject
				m.Escalation = shadway.Escalation{RequireApproval: []string{"cancel_subscription"}}
			},
			action: cancel,
			want:   shadway.Pause, reason: "escalate:approval_required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := base()
			if tc.mutate != nil {
				tc.mutate(&m)
			}
			now := ref
			if !tc.now.IsZero() {
				now = tc.now
			}
			got := gateway.Evaluate(m, tc.action, tc.state, now)
			if got.Verdict != tc.want {
				t.Errorf("verdict = %s, want %s", got.Verdict, tc.want)
			}
			if got.Reason != tc.reason {
				t.Errorf("reason = %q, want %q", got.Reason, tc.reason)
			}
			if got.MandateVersion != m.Version {
				t.Errorf("mandate version = %d, want %d", got.MandateVersion, m.Version)
			}
		})
	}
}

// TestReadAndConsequentialBudgetsAreSeparate pins the contract-version-N+1
// behavior: the mandate-wide MaxActions counts only consequential actions, while
// read actions draw on their own MaxReadActions. The old contract charged both to
// one counter; these cases prove they no longer share it — a read passes a
// spent-out action budget, and a consequential action passes a spent-out read
// budget, each stopped only by its own cap.
func TestReadAndConsequentialBudgetsAreSeparate(t *testing.T) {
	t.Parallel()

	// A mandate that permits one read action and one consequential action, with a
	// tight cap on each so the boundaries are easy to hit.
	mandate := func() shadway.Mandate {
		return shadway.Mandate{
			Version:   4,
			ExpiresAt: future,
			Allow: []shadway.Rule{
				{ID: "allow-read", Action: "research.read"},
				{ID: "allow-send", Action: "email.send"},
			},
			Limits:     shadway.Limits{MaxActions: 2, MaxReadActions: 3},
			OnBoundary: shadway.BoundaryPause,
		}
	}
	read := shadway.Action{Name: "research.read", Effect: shadway.EffectRead}
	send := shadway.Action{Name: "email.send", Effect: shadway.EffectWrite}

	cases := []struct {
		name   string
		action shadway.Action
		state  gateway.State
		want   shadway.Verdict
		reason string
	}{
		{
			name:   "read passes a spent-out action budget",
			action: read,
			state:  gateway.State{ActionCount: 2}, // consequential budget full, read budget empty
			want:   shadway.Allow, reason: "allowed",
		},
		{
			name:   "read is capped by its own read budget",
			action: read,
			state:  gateway.State{ReadActionCount: 3},
			want:   shadway.Deny, reason: "limit_exceeded:read_actions",
		},
		{
			name:   "consequential action passes a spent-out read budget",
			action: send,
			state:  gateway.State{ReadActionCount: 3}, // read budget full, action budget empty
			want:   shadway.Allow, reason: "allowed",
		},
		{
			name:   "consequential action is capped by the action budget",
			action: send,
			state:  gateway.State{ActionCount: 2},
			want:   shadway.Deny, reason: "limit_exceeded:actions",
		},
		{
			// An unclassified (legacy zero-Effect) action is charged to the stricter
			// consequential budget, never the read budget — the fail-closed default.
			name:   "unclassified action draws on the action budget",
			action: shadway.Action{Name: "email.send"},
			state:  gateway.State{ActionCount: 2},
			want:   shadway.Deny, reason: "limit_exceeded:actions",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := gateway.Evaluate(mandate(), tc.action, tc.state, ref)
			if got.Verdict != tc.want || got.Reason != tc.reason {
				t.Fatalf("Evaluate = %+v, want verdict=%s reason=%q", got, tc.want, tc.reason)
			}
		})
	}
}
