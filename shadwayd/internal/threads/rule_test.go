package threads

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ruleproposals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulewriter"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// contactWriter writes every sentence as "ask the job owner before
// contacting anyone", which covers the starter rule that asks only before a
// first contact outside the workspace, so adding it replaces that one.
type contactWriter struct{ calls int }

func (w *contactWriter) Write(context.Context, string, rulewriter.Workspace) (rulewriter.Draft, error) {
	w.calls++
	return rulewriter.Draft{Rule: rules.Rule{
		Outcome: rules.Ask, Activities: []rules.Activity{rules.Contact}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner},
	}}, nil
}

func ruleFixture(t *testing.T, s *script) (*fixture, *ruleproposals.Service, *service.WorkspaceRules, *contactWriter) {
	writer := &contactWriter{}
	var (
		proposals *ruleproposals.Service
		workspace *service.WorkspaceRules
	)
	f := newFixture(t, s.plan, func(d *Deps) {
		workspace = service.NewWorkspaceRules(d.Store, time.Now, nil).WithWriter(writer)
		proposals = ruleproposals.New(d.Store, workspace, time.Now)
		d.Rules = proposals
	})
	return f, proposals, workspace, writer
}

var proposingARule = func(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	return turnCompletion(Turn{Action: actionRule, Reply: "Want this as a rule for every job?",
		Rule: &RuleSpec{Sentence: "Ask me before contacting anyone."}}), nil
}

func TestAStandingPolicyBecomesARuleTheAdminAdds(t *testing.T) {
	f, proposals, workspace, _ := ruleFixture(t, &script{steps: []planFunc{proposingARule}})
	thread, _ := f.send("", "client-msg-1", "Always check with me before you contact anyone.", 0)
	reply := thread.Messages[len(thread.Messages)-1]
	if reply.Rule == nil {
		t.Fatalf("reply %q carries no rule", reply.Text)
	}
	if reply.Rule.Status != "proposed" || reply.Rule.Note == nil || !strings.Contains(*reply.Rule.Note, "covers") {
		t.Fatalf("rule = %+v, want it proposed and saying which rule it replaces", reply.Rule)
	}
	if reply.Text != "Want this as a rule for every job?" {
		t.Fatalf("reply = %q", reply.Text)
	}

	member := f.p
	if _, err := proposals.Add(f.ctx, member, reply.Rule.Id); !errors.Is(err, ruleproposals.ErrAdminOnly) {
		t.Fatalf("a member's add = %v, want admin only", err)
	}
	admin := f.p
	admin.OrgAdmin = true
	added, err := proposals.Add(f.ctx, admin, reply.Rule.Id)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Rule.Rule.Id != added.RuleID {
		t.Fatalf("card read rule %q, saved %q; want the id it is saved under", reply.Rule.Rule.Id, added.RuleID)
	}
	again, err := proposals.Add(f.ctx, admin, reply.Rule.Id)
	if err != nil || again.RuleID != added.RuleID {
		t.Fatalf("second add = %+v, %v; want the first unchanged", again, err)
	}
	saved, err := workspace.List(f.ctx, f.p.OrgID, f.p.Mode, service.RuleFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var mine, firstContact int
	for _, r := range saved {
		if r.Rule.ID == added.RuleID {
			mine++
		}
		if reach := r.Rule.Conditions.Reaching; reach != nil && reach.FirstTime {
			firstContact++
		}
	}
	if mine != 1 || firstContact != 0 {
		t.Fatalf("rules = %d added, %d first-contact rules left; want the new rule once and the one it covers gone", mine, firstContact)
	}
	view, err := f.svc.Get(f.ctx, f.p, thread.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got := view.Messages[len(view.Messages)-1].Rule; got == nil || got.Status != "added" || got.RuleId == nil {
		t.Fatalf("card after adding = %+v", got)
	}
}

func TestAMemberAsksAnAdminToAddTheRule(t *testing.T) {
	f, proposals, _, _ := ruleFixture(t, &script{steps: []planFunc{proposingARule}})
	thread, _ := f.send("", "client-msg-1", "Always check with me before you contact anyone.", 0)
	id := thread.Messages[len(thread.Messages)-1].Rule.Id
	someoneElse := f.p
	someoneElse.ActorID = "act_someone_else"
	if _, err := proposals.Request(f.ctx, someoneElse, id); !errors.Is(err, ruleproposals.ErrNotYours) {
		t.Fatalf("someone else's request = %v, want refused", err)
	}
	if _, err := proposals.Request(f.ctx, f.p, id); err != nil {
		t.Fatal(err)
	}
	admin := f.p
	admin.ActorID, admin.OrgAdmin = "act_admin", true
	waiting, err := proposals.Requested(f.ctx, admin, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(waiting, func(p storage.RuleProposal) bool { return p.ID == id }) {
		t.Fatalf("requests = %+v, want the member's", waiting)
	}
	dismissed, err := proposals.Dismiss(f.ctx, admin, id)
	if err != nil || dismissed.Status != storage.RuleDismissed {
		t.Fatalf("dismiss = %+v, %v", dismissed, err)
	}
	if _, err := proposals.Add(f.ctx, admin, id); !errors.Is(err, storage.ErrProposalSettled) {
		t.Fatalf("adding a dismissed rule = %v, want already settled", err)
	}
}

func TestARetriedReplyProposesTheRuleOnce(t *testing.T) {
	f, proposals, _, writer := ruleFixture(t, &script{steps: []planFunc{proposingARule}})
	thread, _ := f.send("", "client-msg-1", "Always check with me before you contact anyone.", 0)
	reply := thread.Messages[len(thread.Messages)-1]
	again, err := proposals.Propose(f.ctx, f.p, thread.Id, reply.Id, "Ask me before contacting anyone.")
	if err != nil || again.ID != reply.Rule.Id {
		t.Fatalf("retry = %+v, %v; want the first proposal", again, err)
	}
	if writer.calls != 1 {
		t.Fatalf("writer ran %d times, want once", writer.calls)
	}
}
