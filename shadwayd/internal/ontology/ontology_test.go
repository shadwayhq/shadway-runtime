package ontology_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
)

// baseInput is a minimal, valid mandate: one capability, one action, an
// objective. Tests clone it and mutate one facet so each case reads as "this
// authority feature compiles to this runtime shape".
func baseInput() ontology.Input {
	return ontology.Input{
		MandateID: "mnd_1",
		TaskID:    "mnd_1",
		Version:   1,
		Principal: "org_acme",
		Subject:   "acme@example.com",
		Family:    "collections",
		Objective: "collect the outstanding invoice",
		Capabilities: []ontology.Capability{{
			Name:          "email",
			Namespace:     "email",
			CredentialRef: "cred_email",
			Actions:       []ontology.Action{{Name: "email.send"}},
		}},
	}
}

func mustCompile(t *testing.T, in ontology.Input) ontology.Output {
	t.Helper()
	out, err := ontology.Compile(in)
	if err != nil {
		t.Fatalf("Compile: unexpected error: %v", err)
	}
	return out
}

// compileErr asserts Compile fails with the expected code and (when given) param.
func compileErr(t *testing.T, in ontology.Input, code ontology.Code, param string) {
	t.Helper()
	_, err := ontology.Compile(in)
	var oe *ontology.Error
	if !errors.As(err, &oe) {
		t.Fatalf("Compile: want *ontology.Error, got %v", err)
	}
	if oe.Code != code {
		t.Fatalf("Compile: code = %q, want %q (err: %v)", oe.Code, code, oe)
	}
	if param != "" && oe.Param != param {
		t.Fatalf("Compile: param = %q, want %q (err: %v)", oe.Param, param, oe)
	}
}

func findAllow(t *testing.T, m shadway.Mandate, action string) shadway.Rule {
	t.Helper()
	for _, r := range m.Allow {
		if r.Action == action {
			return r
		}
	}
	t.Fatalf("no allow rule for action %q", action)
	return shadway.Rule{}
}

func f32(v float32) *float32 { return &v }
func ptr[T any](v T) *T      { return &v }

func TestCompileMinimalMandate(t *testing.T) {
	out := mustCompile(t, baseInput())
	m := out.Mandate

	if m.ID != "mnd_1" || m.TaskID != "mnd_1" || m.Version != 1 {
		t.Errorf("identity = %+v", m)
	}
	if m.Principal != "org_acme" || m.Subject != "acme@example.com" {
		t.Errorf("principal/subject = %q/%q", m.Principal, m.Subject)
	}
	if len(m.Capabilities) != 1 || m.Capabilities[0] != "email" {
		t.Errorf("capabilities = %v, want [email]", m.Capabilities)
	}
	if len(m.Allow) != 1 || m.Allow[0].Action != "email.send" {
		t.Errorf("allow = %+v, want one rule for email.send", m.Allow)
	}
	if m.OnBoundary != shadway.BoundaryPause {
		t.Errorf("OnBoundary = %v, want Pause", m.OnBoundary)
	}
	if !m.ExpiresAt.Equal(ontology.NeverExpires) {
		t.Errorf("ExpiresAt = %v, want NeverExpires sentinel", m.ExpiresAt)
	}
	if out.Task.Goal != "collect the outstanding invoice" || out.Task.Family != "collections" {
		t.Errorf("task = %+v", out.Task)
	}
	if len(out.Task.Grants) != 1 || out.Task.Grants[0].Capability != "email" ||
		out.Task.Grants[0].CredentialRef != "cred_email" {
		t.Errorf("grants = %+v", out.Task.Grants)
	}
	// The compiler must always hand the signer valid authority.
	if err := m.Validate(); err != nil {
		t.Errorf("compiled mandate does not validate: %v", err)
	}
}

func TestCompileRejectsNoCapabilities(t *testing.T) {
	in := baseInput()
	in.Capabilities = nil
	compileErr(t, in, ontology.CodeInvalidRequest, "")
}

func TestExpiresAtAndDeadlinePreserved(t *testing.T) {
	in := baseInput()
	exp := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	in.ExpiresAt = exp
	in.Deadline = due
	m := mustCompile(t, in).Mandate
	if !m.ExpiresAt.Equal(exp) {
		t.Errorf("ExpiresAt = %v, want %v", m.ExpiresAt, exp)
	}
	if !m.Deadline.Equal(due) {
		t.Errorf("Deadline = %v, want %v", m.Deadline, due)
	}
}

func TestBuiltInExpandsToSortedAllowRules(t *testing.T) {
	in := baseInput()
	in.Capabilities[0].Actions = []ontology.Action{
		{Name: "email.send"}, {Name: "email.reply"}, {Name: "email.archive"},
	}
	m := mustCompile(t, in).Mandate
	got := make([]string, len(m.Allow))
	for i, r := range m.Allow {
		got[i] = r.Action
		if r.ID != "allow-"+r.Action {
			t.Errorf("rule id = %q, want deterministic allow-<action>", r.ID)
		}
	}
	want := []string{"email.archive", "email.reply", "email.send"}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("allow actions = %v, want sorted %v", got, want)
	}
}

func TestCapabilitiesSharingNamespaceDedupe(t *testing.T) {
	in := baseInput()
	in.Capabilities = []ontology.Capability{
		{Name: "email.send", Namespace: "email", CredentialRef: "cred_email",
			Actions: []ontology.Action{{Name: "email.send"}}},
		{Name: "email.reply", Namespace: "email", CredentialRef: "cred_email",
			Actions: []ontology.Action{{Name: "email.reply"}}},
	}
	out := mustCompile(t, in)
	if len(out.Mandate.Capabilities) != 1 || out.Mandate.Capabilities[0] != "email" {
		t.Errorf("capabilities = %v, want single [email]", out.Mandate.Capabilities)
	}
	if len(out.Task.Grants) != 1 {
		t.Errorf("grants = %+v, want one per namespace", out.Task.Grants)
	}
	if len(out.Mandate.Allow) != 2 {
		t.Errorf("allow = %+v, want one rule per action", out.Mandate.Allow)
	}
}

func TestConflictingCredentialForNamespaceIsInternal(t *testing.T) {
	in := baseInput()
	in.Capabilities = []ontology.Capability{
		{Name: "email.send", Namespace: "email", CredentialRef: "cred_a",
			Actions: []ontology.Action{{Name: "email.send"}}},
		{Name: "email.reply", Namespace: "email", CredentialRef: "cred_b",
			Actions: []ontology.Action{{Name: "email.reply"}}},
	}
	compileErr(t, in, ontology.CodeInternal, "")
}

func TestActionOutsideItsNamespaceIsInternal(t *testing.T) {
	in := baseInput()
	in.Capabilities[0].Actions = []ontology.Action{{Name: "sms.send"}} // namespace says email
	compileErr(t, in, ontology.CodeInternal, "")
}

// ── approval ─────────────────────────────────────────────────────────────────

func TestApprovalRequiredForCompilesToSignedEscalation(t *testing.T) {
	in := baseInput()
	in.Authority.Approval = &gen.ApprovalAuthority{RequiredFor: &[]string{"email.send"}}
	m := mustCompile(t, in).Mandate
	if len(m.Escalation.RequireApproval) != 1 || m.Escalation.RequireApproval[0] != "email.send" {
		t.Errorf("RequireApproval = %v, want [email.send]", m.Escalation.RequireApproval)
	}
}

func TestApprovalRequiredForRejectsActionOutsideCapabilities(t *testing.T) {
	in := baseInput()
	in.Authority.Approval = &gen.ApprovalAuthority{RequiredFor: &[]string{"phone.call"}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.approval.required_for")
}

func TestApprovalRequiredForRejectsMalformedAndDuplicate(t *testing.T) {
	cases := map[string][]string{
		"not an action name": {"send"},
		"listed twice":       {"email.send", "email.send"},
	}
	for name, required := range cases {
		t.Run(name, func(t *testing.T) {
			in := baseInput()
			in.Authority.Approval = &gen.ApprovalAuthority{RequiredFor: &required}
			compileErr(t, in, ontology.CodeInvalidParameter, "authority.approval.required_for")
		})
	}
}

// ── spend ────────────────────────────────────────────────────────────────────

func TestSpendMaximumAndThreshold(t *testing.T) {
	in := baseInput()
	in.Authority.Spend = &gen.SpendAuthority{
		Maximum:           gen.Money{Amount: 500000, Currency: "usd"},
		ApprovalThreshold: &gen.Money{Amount: 100000, Currency: "usd"},
	}
	m := mustCompile(t, in).Mandate
	if m.Limits.MaxSpendMinor != 500000 {
		t.Errorf("MaxSpendMinor = %d, want 500000", m.Limits.MaxSpendMinor)
	}
	if m.Escalation.SpendAboveMinor != 100000 {
		t.Errorf("SpendAboveMinor = %d, want 100000", m.Escalation.SpendAboveMinor)
	}
}

func TestSpendThresholdCurrencyMismatch(t *testing.T) {
	in := baseInput()
	in.Authority.Spend = &gen.SpendAuthority{
		Maximum:           gen.Money{Amount: 500000, Currency: "usd"},
		ApprovalThreshold: &gen.Money{Amount: 100000, Currency: "eur"},
	}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.spend.approval_threshold")
}

func TestSpendThresholdNotBelowMaximum(t *testing.T) {
	in := baseInput()
	in.Authority.Spend = &gen.SpendAuthority{
		Maximum:           gen.Money{Amount: 500000, Currency: "usd"},
		ApprovalThreshold: &gen.Money{Amount: 500000, Currency: "usd"},
	}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.spend.approval_threshold")
}

func TestSpendMaximumNegative(t *testing.T) {
	in := baseInput()
	in.Authority.Spend = &gen.SpendAuthority{Maximum: gen.Money{Amount: -1, Currency: "usd"}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.spend.maximum")
}

func TestMaximumActions(t *testing.T) {
	in := baseInput()
	in.Authority.MaximumActions = ptr(42)
	m := mustCompile(t, in).Mandate
	if m.Limits.MaxActions != 42 {
		t.Errorf("MaxActions = %d, want 42", m.Limits.MaxActions)
	}

	in.Authority.MaximumActions = ptr(-1)
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.maximum_actions")
}

// withSource is baseInput plus one granted evidence source, the shape that earns
// the default read and retrieval budgets.
func withSource() ontology.Input {
	in := baseInput()
	in.Sources = []ontology.Source{{Name: "gmail", InstanceID: "src_gmail_1"}}
	return in
}

func TestReadBudgetsDefaultOnlyWhenSourcesAreGranted(t *testing.T) {
	// A mandate that grants no source retrieves nothing, so it earns no default
	// read or retrieval budget — the fields stay zero (unbounded here).
	bare := mustCompile(t, baseInput()).Mandate
	if bare.Limits.MaxReadActions != 0 || bare.Limits.MaxRetrievals != 0 ||
		bare.Limits.MaxRetrievalSpendNanoUSD != 0 {
		t.Errorf("source-less mandate got budgets = %+v, want all zero", bare.Limits)
	}

	// Granting a source makes the mandate investigation-shaped, so it earns the
	// generous defaults without the author naming them.
	sourced := mustCompile(t, withSource()).Mandate
	if sourced.Limits.MaxReadActions == 0 || sourced.Limits.MaxRetrievals == 0 ||
		sourced.Limits.MaxRetrievalSpendNanoUSD == 0 {
		t.Errorf("source-granting mandate got budgets = %+v, want defaults applied", sourced.Limits)
	}
}

func TestReadBudgetsExplicitOverrideWins(t *testing.T) {
	in := withSource()
	in.Authority.MaximumReadActions = ptr(7)
	in.Authority.MaximumRetrievals = ptr(9)
	in.Authority.MaximumRetrievalSpendNanoUsd = ptr(int64(123_000_000))
	m := mustCompile(t, in).Mandate
	if m.Limits.MaxReadActions != 7 || m.Limits.MaxRetrievals != 9 ||
		m.Limits.MaxRetrievalSpendNanoUSD != 123_000_000 {
		t.Errorf("explicit budgets = %+v, want the caller's values, not the defaults", m.Limits)
	}
}

func TestReadBudgetsRejectNegatives(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(*gen.Authority)
		param string
	}{
		{"read actions", func(a *gen.Authority) { a.MaximumReadActions = ptr(-1) }, "authority.maximum_read_actions"},
		{"retrievals", func(a *gen.Authority) { a.MaximumRetrievals = ptr(-1) }, "authority.maximum_retrievals"},
		{"retrieval spend", func(a *gen.Authority) { a.MaximumRetrievalSpendNanoUsd = ptr(int64(-1)) }, "authority.maximum_retrieval_spend_nano_usd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := withSource()
			tc.set(&in.Authority)
			compileErr(t, in, ontology.CodeInvalidParameter, tc.param)
		})
	}
}

// ── hard rules ───────────────────────────────────────────────────────────────

func TestHardRuleAttachesConstraintToAction(t *testing.T) {
	in := baseInput()
	in.Capabilities[0].Actions = []ontology.Action{{Name: "email.send"}, {Name: "email.reply"}}
	in.Authority.Rules = &[]gen.AuthorityRule{{
		Capability: "email",
		Action:     ptr("email.send"),
		Where:      &[]gen.ParameterConstraint{{Param: "recipient_domain", Equals: "acme.com"}},
	}}
	m := mustCompile(t, in).Mandate

	send := findAllow(t, m, "email.send")
	if len(send.Constraints) != 1 || send.Constraints[0].Key != "recipient_domain" {
		t.Fatalf("email.send constraints = %+v", send.Constraints)
	}
	if len(send.Constraints[0].OneOf) != 1 || send.Constraints[0].OneOf[0] != "acme.com" {
		t.Errorf("equals should compile to a single-member one_of, got %+v", send.Constraints[0].OneOf)
	}
	// A rule naming one action must not bleed onto its siblings.
	if reply := findAllow(t, m, "email.reply"); len(reply.Constraints) != 0 {
		t.Errorf("email.reply should be unconstrained, got %+v", reply.Constraints)
	}
}

func TestHardRuleWithoutActionBoundsWholeCapability(t *testing.T) {
	in := baseInput()
	in.Capabilities[0].Actions = []ontology.Action{{Name: "email.send"}, {Name: "email.reply"}}
	in.Authority.Rules = &[]gen.AuthorityRule{{
		Capability: "email",
		Where:      &[]gen.ParameterConstraint{{Param: "size", Max: f32(10)}},
	}}
	m := mustCompile(t, in).Mandate
	for _, action := range []string{"email.send", "email.reply"} {
		r := findAllow(t, m, action)
		if len(r.Constraints) != 1 || r.Constraints[0].Key != "size" || r.Constraints[0].Max == nil {
			t.Errorf("%s should carry the size bound, got %+v", action, r.Constraints)
		}
	}
}

func TestHardRuleUnknownCapability(t *testing.T) {
	in := baseInput()
	in.Authority.Rules = &[]gen.AuthorityRule{{Capability: "phone",
		Where: &[]gen.ParameterConstraint{{Param: "x", Equals: 1}}}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.rules[0].capability")
}

func TestHardRuleUnknownAction(t *testing.T) {
	in := baseInput()
	in.Authority.Rules = &[]gen.AuthorityRule{{Capability: "email", Action: ptr("email.delete"),
		Where: &[]gen.ParameterConstraint{{Param: "x", Equals: 1}}}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.rules[0].action")
}

func TestHardRuleDuplicateConstraintKey(t *testing.T) {
	in := baseInput()
	in.Authority.Rules = &[]gen.AuthorityRule{
		{Capability: "email", Action: ptr("email.send"),
			Where: &[]gen.ParameterConstraint{{Param: "amount_minor", Max: f32(100)}}},
		{Capability: "email", Action: ptr("email.send"),
			Where: &[]gen.ParameterConstraint{{Param: "amount_minor", Min: f32(1)}}},
	}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.rules[1].where")
}

func TestConstraintWithNoOperator(t *testing.T) {
	in := baseInput()
	in.Authority.Rules = &[]gen.AuthorityRule{{Capability: "email", Action: ptr("email.send"),
		Where: &[]gen.ParameterConstraint{{Param: "amount_minor"}}}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.rules[0].where[0]")
}

func TestConstraintMinExceedsMax(t *testing.T) {
	in := baseInput()
	in.Authority.Rules = &[]gen.AuthorityRule{{Capability: "email", Action: ptr("email.send"),
		Where: &[]gen.ParameterConstraint{{Param: "n", Min: f32(10), Max: f32(1)}}}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.rules[0].where[0]")
}

func TestSpendBearingActionCarriesFlag(t *testing.T) {
	in := baseInput()
	in.Capabilities[0].Actions = []ontology.Action{{Name: "email.send", SpendBearing: true}}
	m := mustCompile(t, in).Mandate
	if !findAllow(t, m, "email.send").SpendBearing {
		t.Error("spend-bearing action should produce a spend-bearing rule")
	}
}

// ── per-capability limits & quiet hours ──────────────────────────────────────

func TestCapabilityLimitsActionsAndRate(t *testing.T) {
	in := baseInput()
	in.Authority.CapabilityLimits = &[]gen.CapabilityLimit{{
		Capability:     "email",
		MaximumActions: ptr(20),
		Rate:           &gen.RateLimit{Interval: "7d", Maximum: 5},
	}}
	m := mustCompile(t, in).Mandate
	cl, ok := m.Limits.ForCapability("email")
	if !ok {
		t.Fatal("no per-capability limit for email")
	}
	if cl.MaxActions != 20 || cl.MaxPerWindow != 5 || cl.Window != 7*24*time.Hour {
		t.Errorf("capability limit = %+v", cl)
	}
}

func TestCapabilityLimitUnknownCapability(t *testing.T) {
	in := baseInput()
	in.Authority.CapabilityLimits = &[]gen.CapabilityLimit{{Capability: "phone", MaximumActions: ptr(1)}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.capability_limits[0].capability")
}

func TestCapabilityLimitDuplicate(t *testing.T) {
	in := baseInput()
	in.Authority.CapabilityLimits = &[]gen.CapabilityLimit{
		{Capability: "email", MaximumActions: ptr(1)},
		{Capability: "email", MaximumActions: ptr(2)},
	}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.capability_limits[1].capability")
}

func TestCapabilityLimitNoCeiling(t *testing.T) {
	in := baseInput()
	in.Authority.CapabilityLimits = &[]gen.CapabilityLimit{{Capability: "email"}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.capability_limits[0]")
}

func TestCapabilityLimitBadInterval(t *testing.T) {
	in := baseInput()
	in.Authority.CapabilityLimits = &[]gen.CapabilityLimit{{
		Capability: "email", Rate: &gen.RateLimit{Interval: "7y", Maximum: 5},
	}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.capability_limits[0].rate.interval")
}

func TestQuietHoursAppliesToEveryNamespace(t *testing.T) {
	in := baseInput()
	in.Capabilities = []ontology.Capability{
		{Name: "email", Namespace: "email", CredentialRef: "c1", Actions: []ontology.Action{{Name: "email.send"}}},
		{Name: "phone", Namespace: "phone", CredentialRef: "c2", Actions: []ontology.Action{{Name: "phone.call"}}},
	}
	in.Authority.QuietHours = &gen.QuietHours{
		Start: "18:00", End: "09:00", Timezone: "America/New_York",
		Weekdays: &[]gen.QuietHoursWeekdays{gen.Monday, gen.Friday},
	}
	m := mustCompile(t, in).Mandate
	for _, ns := range []string{"email", "phone"} {
		cl, ok := m.Limits.ForCapability(ns)
		if !ok || cl.Quiet == nil {
			t.Fatalf("%s missing quiet window: %+v", ns, cl)
		}
		if cl.Quiet.StartMinute != 18*60 || cl.Quiet.EndMinute != 9*60 || cl.Quiet.TimeZone != "America/New_York" {
			t.Errorf("%s quiet = %+v", ns, cl.Quiet)
		}
		if len(cl.Quiet.Days) != 2 || cl.Quiet.Days[0] != time.Monday || cl.Quiet.Days[1] != time.Friday {
			t.Errorf("%s quiet days = %v", ns, cl.Quiet.Days)
		}
	}
}

func TestQuietHoursMergesWithCapabilityLimit(t *testing.T) {
	in := baseInput()
	in.Authority.CapabilityLimits = &[]gen.CapabilityLimit{{Capability: "email", MaximumActions: ptr(3)}}
	in.Authority.QuietHours = &gen.QuietHours{Start: "22:00", End: "06:00", Timezone: "UTC"}
	cl, ok := mustCompile(t, in).Mandate.Limits.ForCapability("email")
	if !ok || cl.MaxActions != 3 || cl.Quiet == nil {
		t.Errorf("email limit should carry both count and quiet: %+v", cl)
	}
}

func TestQuietHoursBadClock(t *testing.T) {
	in := baseInput()
	in.Authority.QuietHours = &gen.QuietHours{Start: "9am", End: "17:00", Timezone: "UTC"}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.quiet_hours.start")
}

func TestQuietHoursBadTimezone(t *testing.T) {
	in := baseInput()
	in.Authority.QuietHours = &gen.QuietHours{Start: "09:00", End: "17:00", Timezone: "Mars/Phobos"}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.quiet_hours.timezone")
}

// ── prohibitions & success ───────────────────────────────────────────────────

func TestProhibitedActions(t *testing.T) {
	in := baseInput()
	in.Authority.ProhibitedActions = &[]string{"change_password", "add_payment_method"}
	m := mustCompile(t, in).Mandate
	if len(m.Prohibitions) != 2 || m.Prohibitions[0] != "change_password" {
		t.Errorf("prohibitions = %v", m.Prohibitions)
	}
}

func TestSuccessCriteria(t *testing.T) {
	in := baseInput()
	in.Authority.SuccessCriteria = &[]gen.SuccessCriterion{
		{Fact: "invoice_status", Equals: "paid"},
		{Fact: "amount_paid", Min: f32(1)},
	}
	m := mustCompile(t, in).Mandate
	if len(m.Success) != 2 {
		t.Fatalf("success = %+v", m.Success)
	}
	if m.Success[0].Key != "invoice_status" || len(m.Success[0].OneOf) != 1 || m.Success[0].OneOf[0] != "paid" {
		t.Errorf("success[0] = %+v", m.Success[0])
	}
	if m.Success[1].Key != "amount_paid" || m.Success[1].Min == nil {
		t.Errorf("success[1] = %+v", m.Success[1])
	}
}

func TestSuccessDuplicateFact(t *testing.T) {
	in := baseInput()
	in.Authority.SuccessCriteria = &[]gen.SuccessCriterion{
		{Fact: "x", Equals: 1}, {Fact: "x", Equals: 2},
	}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.success_criteria[1].fact")
}

func TestSuccessEmptyFact(t *testing.T) {
	in := baseInput()
	in.Authority.SuccessCriteria = &[]gen.SuccessCriterion{{Equals: 1}}
	compileErr(t, in, ontology.CodeInvalidParameter, "authority.success_criteria[0].fact")
}

func TestGuidancePassesThroughNotIntoMandate(t *testing.T) {
	in := baseInput()
	in.Guidance = []string{"prefer email over phone", "be concise"}
	out := mustCompile(t, in)
	if len(out.Guidance) != 2 || out.Guidance[0] != "prefer email over phone" {
		t.Errorf("guidance not echoed: %v", out.Guidance)
	}
}

// TestSignedBytesAreDeterministic proves the compiler's output does not depend on
// map iteration or catalog order: the same authority always yields the same bytes
// to sign, which is what makes a mandate reproducible.
func TestSignedBytesAreDeterministic(t *testing.T) {
	build := func() shadway.Mandate {
		in := baseInput()
		in.Capabilities = []ontology.Capability{
			{Name: "phone", Namespace: "phone", CredentialRef: "c2",
				Actions: []ontology.Action{{Name: "phone.call"}, {Name: "phone.text"}}},
			{Name: "email", Namespace: "email", CredentialRef: "c1",
				Actions: []ontology.Action{{Name: "email.send"}, {Name: "email.reply"}}},
		}
		in.Authority.QuietHours = &gen.QuietHours{Start: "18:00", End: "09:00", Timezone: "UTC"}
		in.Authority.Rules = &[]gen.AuthorityRule{
			{Capability: "email", Where: &[]gen.ParameterConstraint{{Param: "size", Max: f32(5)}}},
		}
		return mustCompile(t, in).Mandate
	}
	a, err := build().SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	b, err := build().SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Error("signing bytes differ across identical compiles")
	}
}

func TestCompileCarriesReachInAStableOrder(t *testing.T) {
	in := baseInput()
	in.Authority.Reach = &gen.Reach{
		Apps:    []string{"google_sheets", "google_drive", "google_sheets"},
		Effects: []gen.RecipeEffectType{gen.RecipeEffectTypeModify, gen.RecipeEffectTypeCreate},
	}
	m := mustCompile(t, in).Mandate
	if m.Reach == nil || !slices.Equal(m.Reach.Apps, []string{"google_drive", "google_sheets"}) ||
		!slices.Equal(m.Reach.Effects, []string{"create", "modify"}) {
		t.Fatalf("reach = %+v", m.Reach)
	}
	if mustCompile(t, baseInput()).Mandate.Reach != nil {
		t.Fatal("an authority without reach compiled one")
	}
}
