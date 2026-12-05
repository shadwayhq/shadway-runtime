package operation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/gateway"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeAuthorizer returns a fixed mandate and spend state, or an error, so the guard
// is tested against a real gateway evaluation without a database.
type fakeAuthorizer struct {
	mandate shadway.Mandate
	state   gateway.State
	err     error
}

func (f fakeAuthorizer) Authorize(context.Context, string) (shadway.Mandate, gateway.State, error) {
	return f.mandate, f.state, f.err
}

// allowingMandate authorizes the named effect actions with room under its limits, so
// a proposal denies or pauses only for a reason the guard itself produces, not for a
// missing allow rule or a breached cap.
func allowingMandate(actions ...string) shadway.Mandate {
	rules := make([]shadway.Rule, 0, len(actions))
	for _, a := range actions {
		rules = append(rules, shadway.Rule{ID: "allow-" + a, Action: a})
	}
	return shadway.Mandate{
		Version:    3,
		ExpiresAt:  time.Now().UTC().Add(24 * time.Hour),
		Allow:      rules,
		Limits:     shadway.Limits{MaxSpendMinor: 100_00, MaxActions: 20},
		OnBoundary: shadway.BoundaryPause,
	}
}

func guardOp() storage.Operation {
	return storage.Operation{ID: "op_guard", Kind: "phone.call", TaskID: "tsk_guard", MandateID: "mnd_guard"}
}

// TestGuardAllowsLowConsequenceEffect proves a reversible, private, no-spend effect
// under an allowing mandate is authorized without a pause.
func TestGuardAllowsLowConsequenceEffect(t *testing.T) {
	g := NewGuard(fakeAuthorizer{mandate: allowingMandate("phone.call/say")}, realClock{})
	dec := g.Assess(context.Background(), guardOp(), EffectProposal{
		Kind: "say", Spec: shadway.ActionSpec{Name: "phone.call/say", Effect: shadway.EffectWrite},
	})
	if dec.Verdict != shadway.Allow {
		t.Fatalf("verdict = %s (%s), want allow", dec.Verdict, dec.Reason)
	}
}

// TestGuardPausesCriticalEffect proves an irreversible external effect pauses for a
// human decision even when the gateway would otherwise allow it, because the
// execution requirements demand approval at that consequence level.
func TestGuardPausesCriticalEffect(t *testing.T) {
	g := NewGuard(fakeAuthorizer{mandate: allowingMandate("phone.call/enroll")}, realClock{})
	dec := g.Assess(context.Background(), guardOp(), EffectProposal{
		Kind: "enroll", Audience: []string{"+15551230000"},
		Spec: shadway.ActionSpec{Name: "phone.call/enroll", Effect: shadway.EffectIrreversible},
	})
	if dec.Verdict != shadway.Pause {
		t.Fatalf("verdict = %s (%s), want pause", dec.Verdict, dec.Reason)
	}
	if dec.NeedKind == "" {
		t.Fatalf("need kind empty on pause, want a need to open")
	}
}

// TestGuardDeniesUnauthorizedEffect proves an effect with no matching allow rule is
// denied by the gateway and the guard passes that denial through.
func TestGuardDeniesUnauthorizedEffect(t *testing.T) {
	g := NewGuard(fakeAuthorizer{mandate: allowingMandate("phone.call/say")}, realClock{})
	dec := g.Assess(context.Background(), guardOp(), EffectProposal{
		Kind: "transfer_funds", Spec: shadway.ActionSpec{Name: "phone.call/transfer_funds", Effect: shadway.EffectWrite},
	})
	if dec.Verdict != shadway.Deny {
		t.Fatalf("verdict = %s (%s), want deny", dec.Verdict, dec.Reason)
	}
}

// TestGuardDeniesWhenAuthorityUnavailable proves the gate fails closed: an
// authorizer error denies rather than letting an effect through unjudged.
func TestGuardDeniesWhenAuthorityUnavailable(t *testing.T) {
	g := NewGuard(fakeAuthorizer{err: errors.New("mandate store down")}, realClock{})
	dec := g.Assess(context.Background(), guardOp(), EffectProposal{
		Kind: "say", Spec: shadway.ActionSpec{Name: "phone.call/say", Effect: shadway.EffectWrite},
	})
	if dec.Verdict != shadway.Deny || dec.Reason != "authority_unavailable" {
		t.Fatalf("verdict = %s reason = %q, want deny/authority_unavailable", dec.Verdict, dec.Reason)
	}
}

func browserOp() storage.Operation {
	return storage.Operation{ID: "op_browser", Kind: "browser.run", TaskID: "tsk_guard", MandateID: "mnd_guard"}
}

// TestGuardParentGrantCoversUnlistedEffects proves a step no rule names is
// covered by its capability's grant: it proceeds, or waits for a person when
// the driver's class policy asks first. Without the grant it stays denied.
func TestGuardParentGrantCoversUnlistedEffects(t *testing.T) {
	cases := []struct {
		name     string
		mandate  shadway.Mandate
		askFirst bool
		want     shadway.Verdict
	}{
		{name: "granted, proceeds", mandate: allowingMandate("browser.run"), want: shadway.Allow},
		{name: "granted, asks first", mandate: allowingMandate("browser.run"), askFirst: true, want: shadway.Pause},
		{name: "not granted", mandate: allowingMandate("phone.call"), want: shadway.Deny},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGuard(fakeAuthorizer{mandate: tc.mandate}, realClock{})
			dec := g.Assess(context.Background(), browserOp(), EffectProposal{
				Kind: "click", GrantedBy: "browser.run", AskFirst: tc.askFirst,
				Spec: shadway.ActionSpec{Name: "browser.run/reversible_write", Effect: shadway.EffectWrite},
			})
			if dec.Verdict != tc.want {
				t.Fatalf("verdict = %s (%s), want %s", dec.Verdict, dec.Reason, tc.want)
			}
		})
	}
}

// TestGuardProhibitionBeatsParentGrant proves an explicitly prohibited step
// stays denied even though its capability is granted.
func TestGuardProhibitionBeatsParentGrant(t *testing.T) {
	m := allowingMandate("browser.run")
	m.Prohibitions = []string{"browser.run/financial"}
	g := NewGuard(fakeAuthorizer{mandate: m}, realClock{})
	dec := g.Assess(context.Background(), browserOp(), EffectProposal{
		Kind: "click", GrantedBy: "browser.run",
		Spec: shadway.ActionSpec{Name: "browser.run/financial", Effect: shadway.EffectIrreversible},
	})
	if dec.Verdict != shadway.Deny {
		t.Fatalf("verdict = %s (%s), want deny", dec.Verdict, dec.Reason)
	}
}

// TestGuardHoldsChangesToTheTasksReach proves a change in a connected app is
// allowed only for an app and kind of change the signed mandate reaches, and
// that effects naming no app are left to the rules.
func TestGuardHoldsChangesToTheTasksReach(t *testing.T) {
	m := allowingMandate("legal.file/save")
	m.Reach = &shadway.Reach{Apps: []string{"google_drive", "google_sheets"}, Effects: []string{"create", "modify", "read"}}
	g := NewGuard(fakeAuthorizer{mandate: m}, realClock{})
	cases := []struct {
		name   string
		params map[string]any
		want   shadway.Verdict
	}{
		{"filing a contract in Drive", map[string]any{"connector": "google_drive", "effect_type": "create"}, shadway.Allow},
		{"sharing the folder", map[string]any{"connector": "google_drive", "effect_type": "change_access"}, shadway.Deny},
		{"an app it was not given", map[string]any{"connector": "google_gmail", "effect_type": "create"}, shadway.Deny},
		{"an app change of no stated kind", map[string]any{"connector": "google_drive"}, shadway.Deny},
		{"a change in no app", map[string]any{"to": "+15551230000"}, shadway.Allow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec := g.Assess(context.Background(), guardOp(), EffectProposal{
				Kind: "save", ActionParams: tc.params,
				Spec: shadway.ActionSpec{Name: "legal.file/save", Effect: shadway.EffectWrite},
			})
			if dec.Verdict != tc.want {
				t.Fatalf("verdict = %s (%s), want %s", dec.Verdict, dec.Reason, tc.want)
			}
			if tc.want == shadway.Deny && dec.Reason != ReasonOutsideReach {
				t.Fatalf("reason = %s, want %s", dec.Reason, ReasonOutsideReach)
			}
		})
	}
}
