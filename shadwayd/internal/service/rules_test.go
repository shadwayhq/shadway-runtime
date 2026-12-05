package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulewriter"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestWorkspaceRulesStartFromTheStarterRules(t *testing.T) {
	_, _, _, store, orgID, actorID, _ := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	svc := service.NewWorkspaceRules(store, time.Now, func(app string) string {
		return map[string]string{"google_calendar": "Google Calendar"}[app]
	})

	list, err := svc.List(ctx, orgID, "test", service.RuleFilter{})
	if err != nil || len(list) != len(rules.Starter(orgID, "test")) || !list[0].Starter {
		t.Fatalf("starter = %+v, %v", list, err)
	}
	if !strings.HasPrefix(list[0].Sentence, "Ask before contacting someone outside ") || list[0].AnswererText != "Job owner" {
		t.Fatalf("first starter rule reads %q, answered by %q", list[0].Sentence, list[0].AnswererText)
	}

	competitors, err := svc.CreateCompanyList(ctx, orgID, "test", actorID, " Competitors ", []string{"WWW.Rival.com", "sam@rival.com", "other.io"})
	if err != nil {
		t.Fatal(err)
	}
	if competitors.Name != "Competitors" || len(competitors.Domains) != 2 || competitors.Domains[0] != "rival.com" {
		t.Fatalf("list = %+v", competitors)
	}
	if _, err := svc.CreateCompanyList(ctx, orgID, "test", actorID, "Bad", []string{"not a domain"}); err == nil {
		t.Fatal("a bad domain was accepted")
	}

	created, err := svc.Create(ctx, orgID, "test", actorID, rules.Rule{
		Outcome: rules.Never, Activities: []rules.Activity{rules.Message}, Instead: rules.InsteadSkip,
		Conditions: rules.Conditions{Reaching: &rules.Reaching{Lists: []string{competitors.ID}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Sentence != "Never message anyone at a company on the Competitors list." || created.Starter {
		t.Fatalf("created = %+v", created)
	}
	list, err = svc.List(ctx, orgID, "test", service.RuleFilter{})
	if err != nil || len(list) != len(rules.Starter(orgID, "test"))+1 || list[0].Starter {
		t.Fatalf("after the first edit = %d rules, %v", len(list), err)
	}

	updated, err := svc.Update(ctx, orgID, "test", actorID, created.Rule.ID, rules.Rule{
		Outcome: rules.Ask, Activities: []rules.Activity{rules.Book}, Apps: []string{"google_calendar"},
		Conditions: rules.Conditions{OnCalendarsOf: []string{"Maya@Acme.com"}}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner},
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Rule.ID != created.Rule.ID || updated.Sentence != "Ask before booking anything in Google Calendar on maya@acme.com's calendar." {
		t.Fatalf("updated = %+v", updated)
	}

	_, err = svc.Create(ctx, orgID, "test", actorID, rules.Rule{
		Outcome: rules.Ask, Activities: []rules.Activity{rules.Agree}, Answerer: &rules.Answerer{Kind: rules.AnswererTeam, Ref: "wrl_missing"},
	})
	var invalid *ontology.Error
	if !errors.As(err, &invalid) {
		t.Fatalf("a missing team = %v", err)
	}

	if err := svc.Delete(ctx, orgID, "test", actorID, created.Rule.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Get(ctx, orgID, "test", created.Rule.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("deleted rule = %v", err)
	}
	if live, _ := svc.List(ctx, orgID, "live", service.RuleFilter{}); len(live) == 0 || !live[0].Starter {
		t.Fatal("the other mode lost its starter rules")
	}
}

// A preview replays a rule over recent changes and names the saved rules it
// overlaps.
func TestPreviewReplaysRecentWork(t *testing.T) {
	_, _, _, store, orgID, actorID, _ := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	svc := service.NewWorkspaceRules(store, time.Now, nil)
	now := time.Now()
	for i, f := range []rules.Facts{
		{App: "google_calendar", Activities: []rules.Activity{rules.Cancel, rules.Delete}, At: now},
		{App: "google_calendar", Activities: []rules.Activity{rules.Cancel, rules.Delete}, At: now},
		{App: "gmail", Activities: []rules.Activity{rules.Message}, At: now},
		{App: "google_calendar", Activities: []rules.Activity{rules.Cancel}, At: now.Add(-40 * 24 * time.Hour)},
	} {
		doc, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RecordRuleCheck(ctx, orgID, "test", "", doc, f.At); err != nil {
			t.Fatalf("check %d: %v", i, err)
		}
	}
	narrow, err := svc.Create(ctx, orgID, "test", actorID, rules.Rule{
		Outcome: rules.Ask, Activities: []rules.Activity{rules.Cancel}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner},
		Conditions: rules.Conditions{Reaching: &rules.Reaching{Outside: true}},
	})
	if err != nil {
		t.Fatal(err)
	}

	p, err := svc.Preview(ctx, orgID, "test", rules.Rule{
		Outcome: rules.Ask, Activities: []rules.Activity{rules.Cancel}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Read.Counts[storage.RuleAsked] != 2 {
		t.Fatalf("would have asked %d times, want 2 (the older one is outside 30 days)", p.Read.Counts[storage.RuleAsked])
	}
	if p.Read.Sentence != "Ask before cancelling a meeting." || len(p.Covers) != 1 || p.Covers[0] != narrow.Rule.ID {
		t.Fatalf("preview = %+v", p)
	}
	if _, _, err := svc.Write(ctx, orgID, "test", "", "Ask before cancelling any meeting"); !errors.Is(err, service.ErrNoRuleWriter) {
		t.Fatalf("write without a model = %v", err)
	}
}

// Filtering by job keeps the rules whose scope covers it.
func TestRulesThatApplyToAJob(t *testing.T) {
	mandates, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	svc := service.NewWorkspaceRules(store, time.Now, nil)
	m, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "book interviews"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, orgID, "test", actorID, rules.Rule{
		Outcome: rules.Ask, Activities: []rules.Activity{rules.Book}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner},
		Scope: rules.Scope{People: []string{"usr_someone_else"}},
	}); err != nil {
		t.Fatal(err)
	}
	all, err := svc.List(ctx, orgID, "test", service.RuleFilter{})
	if err != nil {
		t.Fatal(err)
	}
	mine, err := svc.List(ctx, orgID, "test", service.RuleFilter{MandateID: m.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(mine) != len(all)-1 {
		t.Fatalf("rules for the job = %d of %d; want all but the one scoped to someone else", len(mine), len(all))
	}
}

// writerSeeing records the admission identity its model call would carry.
type writerSeeing struct{ got admission.Identity }

func (w *writerSeeing) Write(ctx context.Context, _ string, _ rulewriter.Workspace) (rulewriter.Draft, error) {
	w.got, _ = admission.IdentityFrom(ctx)
	return rulewriter.Draft{Rule: rules.Rule{Outcome: rules.Ask, Activities: []rules.Activity{rules.Pay}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner}}}, nil
}

// The deployed admission decorator refuses a model call that names no
// workspace, so writing a rule from a sentence must name it.
func TestWritingARuleNamesTheWorkspace(t *testing.T) {
	_, _, _, store, orgID, _, _ := mandateFixture(t, fakeModels{ok: true})
	w := &writerSeeing{}
	svc := service.NewWorkspaceRules(store, time.Now, nil).WithWriter(w)
	if _, _, err := svc.Write(context.Background(), orgID, "test", "", "Ask before paying anything"); err != nil {
		t.Fatal(err)
	}
	if w.got.OrgID != orgID || w.got.Mode != "test" {
		t.Fatalf("writer identity = %+v, want the workspace", w.got)
	}
}
