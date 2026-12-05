package approvalview

import (
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestProjectShowsWhoMayDecideNow(t *testing.T) {
	base := storage.Approval{
		ID: "apr_1", Mode: "live", Status: "pending", Question: "q",
		Action: []byte(`{"capability":"email.send","arguments":{},"consequence":"c"}`),
	}
	unrouted, err := Project(base)
	if err != nil {
		t.Fatal(err)
	}
	if unrouted.Route != nil || unrouted.Assignees == nil || len(unrouted.Assignees) != 0 {
		t.Fatalf("unrouted = %+v / %+v", unrouted.Route, unrouted.Assignees)
	}

	notify := time.Date(2026, 9, 1, 15, 0, 0, 0, time.UTC)
	routed := base
	routed.Route = &storage.ApprovalRouteRecord{
		Route: shadway.ApprovalRoute{
			Tier: shadway.ConsequenceHigh, Assignee: shadway.Assignee{Kind: shadway.AssigneeRole, Ref: "wrl_f"},
			Backup: &shadway.Assignee{Kind: shadway.AssigneePerson, Ref: "user_b"}, NotifyAfter: time.Hour,
			OnTimeout: shadway.OnTimeoutSkip,
		},
		NotifyAt: &notify,
	}
	view, err := Project(routed)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Assignees) != 1 || view.Assignees[0].Id != "wrl_f" || view.Route == nil ||
		string(view.Route.OnTimeout) != "skip" || view.Route.EscalatedAt != nil || !view.Route.EscalatesAt.Equal(notify) {
		t.Fatalf("before escalation = %+v / %+v", view.Assignees, view.Route)
	}
	routed.Route.EscalatedAt = &notify
	view, _ = Project(routed)
	if len(view.Assignees) != 2 || view.Assignees[1].Id != "user_b" {
		t.Fatalf("after escalation assignees = %+v", view.Assignees)
	}
}

func TestProjectShowsTheChoicesAJobOffered(t *testing.T) {
	approval := storage.Approval{
		ID: "apr_1", Mode: "live", Status: "pending", Question: "Book it?",
		Action: []byte(`{"capability":"input.provide","arguments":{},"consequence":"Book it?"}`),
		Metadata: []byte(`{"kind":"input_request","input_choices":` +
			`"[{\"label\":\"Offer Thursday\",\"detail\":\"Before your deadline\",\"suggested\":true},{\"label\":\"Book Oct 20\"}]"}`),
	}
	view, err := Project(approval)
	if err != nil {
		t.Fatal(err)
	}
	if view.Choices == nil || len(*view.Choices) != 2 {
		t.Fatalf("choices = %+v", view.Choices)
	}
	first, second := (*view.Choices)[0], (*view.Choices)[1]
	if first.Label != "Offer Thursday" || first.Detail == nil || *first.Detail != "Before your deadline" || first.Suggested == nil || !*first.Suggested {
		t.Errorf("first = %+v", first)
	}
	if second.Detail != nil || second.Suggested != nil {
		t.Errorf("second = %+v, want no detail and no suggestion", second)
	}

	approval.Metadata = []byte(`{"kind":"input_request"}`)
	if view, _ := Project(approval); view.Choices != nil {
		t.Errorf("open question choices = %+v, want none", view.Choices)
	}
}
