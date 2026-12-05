package protectedstore

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func TestConsentRule_AddListRevoke(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	actorID := ids.New("act")
	if err := s.AddMembership(ctx, subjectID, actorID, "owner"); err != nil {
		t.Fatalf("AddMembership: %v", err)
	}
	putSSN(t, s, orgID, subjectID, "insurance.aetna.member_id", protecteddata.KindInsuranceMemberID)

	rule, err := s.AddConsentRule(ctx, AddConsentRuleParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID, SlotKey: "insurance.aetna.member_id",
		Sink: protecteddata.SinkBrowserField, DestinationPtn: "*.aetna.com",
		Projection: protecteddata.ProjectionFull, CreatedBy: actorID,
	})
	if err != nil {
		t.Fatalf("AddConsentRule: %v", err)
	}

	rules, err := s.ListConsentRules(ctx, orgID, "test", []string{subjectID}, nil, nil, 100)
	if err != nil {
		t.Fatalf("ListConsentRules: %v", err)
	}
	if len(rules) != 1 || rules[0].ID != rule.ID || rules[0].Destination != "*.aetna.com" {
		t.Fatalf("rules = %+v, want the one just added", rules)
	}
	if !rules[0].RevokedAt.IsZero() {
		t.Fatal("a fresh rule reports as revoked")
	}

	if err := s.RevokeConsentRule(ctx, orgID, "test", rule.ID, actorID); err != nil {
		t.Fatalf("RevokeConsentRule: %v", err)
	}
	// Revoke is idempotent.
	if err := s.RevokeConsentRule(ctx, orgID, "test", rule.ID, actorID); err != nil {
		t.Fatalf("second RevokeConsentRule: %v", err)
	}
	rules, err = s.ListConsentRules(ctx, orgID, "test", []string{subjectID}, nil, nil, 100)
	if err != nil {
		t.Fatalf("ListConsentRules after revoke: %v", err)
	}
	if len(rules) != 1 || rules[0].RevokedAt.IsZero() {
		t.Fatalf("rule not shown revoked: %+v", rules)
	}

	// Another org cannot revoke this org's rule.
	if err := s.RevokeConsentRule(ctx, ids.New("org"), "test", rule.ID, actorID); err == nil {
		t.Fatal("cross-org revoke succeeded; want not-found")
	}
}

func TestAddConsentRule_RejectsDisallowedProjection(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	putSSN(t, s, orgID, subjectID, "identity.ssn", protecteddata.KindSSN)

	// An SSN never allows an age_gte projection, so the rule is refused at creation.
	_, err := s.AddConsentRule(ctx, AddConsentRuleParams{
		OrgID: orgID, Mode: "test", SubjectID: subjectID, SlotKey: "identity.ssn",
		Sink: protecteddata.SinkAPIField, DestinationPtn: "irs.gov",
		Projection: protecteddata.ProjectionAgeGTE, CreatedBy: ids.New("act"),
	})
	var ruleErr *RuleError
	if !errors.As(err, &ruleErr) || ruleErr.Param != "projection" {
		t.Fatalf("AddConsentRule err = %v, want a RuleError on projection", err)
	}
}

func TestAddConsentRule_CanonicalizesDestination(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	putSSN(t, s, orgID, subjectID, "insurance.aetna.member_id", protecteddata.KindInsuranceMemberID)

	cases := []struct {
		name      string
		sink      protecteddata.Sink
		raw       string
		want      string
		wantParam string
	}{
		{name: "origin drops path", sink: protecteddata.SinkBrowserField, raw: "HTTPS://Portal.Aetna.com/login?x=1", want: "https://portal.aetna.com"},
		{name: "host from url", sink: protecteddata.SinkAPIField, raw: "https://API.aetna.com/v1", want: "api.aetna.com"},
		{name: "wildcard lowercased", sink: protecteddata.SinkBrowserField, raw: "*.Aetna.com", want: "*.aetna.com"},
		{name: "phone", sink: protecteddata.SinkPhoneCounterparty, raw: "+18005551234", want: "+18005551234"},
		{name: "origin needs scheme", sink: protecteddata.SinkBrowserField, raw: "portal.aetna.com", wantParam: "destination"},
		{name: "phone not e164", sink: protecteddata.SinkPhoneCounterparty, raw: "800-555-1234", wantParam: "destination"},
		{name: "phone wildcard", sink: protecteddata.SinkPhoneCounterparty, raw: "*.aetna.com", wantParam: "destination"},
		{name: "wildcard with path", sink: protecteddata.SinkAPIField, raw: "*.aetna.com/x", wantParam: "destination"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projection := protecteddata.ProjectionFull
			if tc.sink == protecteddata.SinkPhoneCounterparty {
				projection = protecteddata.ProjectionLast4
			}
			rule, err := s.AddConsentRule(ctx, AddConsentRuleParams{
				OrgID: orgID, Mode: "test", SubjectID: subjectID, SlotKey: "insurance.aetna.member_id",
				Sink: tc.sink, DestinationPtn: tc.raw, Projection: projection, CreatedBy: ids.New("act"),
			})
			if tc.wantParam != "" {
				var ruleErr *RuleError
				if !errors.As(err, &ruleErr) || ruleErr.Param != tc.wantParam {
					t.Fatalf("err = %v, want a RuleError on %s", err, tc.wantParam)
				}
				return
			}
			if err != nil {
				t.Fatalf("AddConsentRule: %v", err)
			}
			if rule.Destination != tc.want {
				t.Fatalf("destination = %q, want %q", rule.Destination, tc.want)
			}
		})
	}
}

func TestListAccessEvents_ShowsLifecycleNeverValue(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	subjectID, orgID := seedSubject(t, s)
	actorID := ids.New("act")
	if err := s.AddMembership(ctx, subjectID, actorID, "owner"); err != nil {
		t.Fatalf("AddMembership: %v", err)
	}
	meta := putSSN(t, s, orgID, subjectID, "identity.ssn", protecteddata.KindSSN)

	events, err := s.ListAccessEvents(ctx, orgID, "test", meta.ID, actorID, nil, nil, 100)
	if err != nil {
		t.Fatalf("ListAccessEvents: %v", err)
	}
	// PutValue records a 'created' event; that is the whole trail so far.
	if len(events) != 1 || events[0].Event != "created" {
		t.Fatalf("events = %+v, want one 'created'", events)
	}
}
