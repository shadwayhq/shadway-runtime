package service

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// routingWorkspace seeds an organization with people and returns a store
// over it. It skips without a test database.
func routingWorkspace(t *testing.T, people int) (*storage.Store, string, []string) {
	t.Helper()
	dsn := os.Getenv("SHADWAYD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Routing", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	users := make([]string, people)
	for i := range users {
		users[i] = ids.New("user")
		actor := ids.New("act")
		if _, err := pool.Exec(ctx, `insert into actors (id, org_id, mode, type, display_name) values ($1, $2, 'live', 'human', 'P')`, actor, orgID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into federated_users (provider, external_user_id, organization_id, actor_id) values ('clerk', $1, $2, $3)`, users[i], orgID, actor); err != nil {
			t.Fatal(err)
		}
	}
	return store, orgID, users
}

// The decide permission is enforced here, server-side, whatever the client
// shows: the assignee always, the backup only after escalation, admins and
// API keys always, and nobody else.
func TestMayDecideFollowsTheRoute(t *testing.T) {
	store, orgID, users := routingWorkspace(t, 4)
	ctx := context.Background()
	finance, lead, backup, stranger := users[0], users[1], users[2], users[3]
	role, err := store.CreateWorkspaceRole(ctx, storage.NewWorkspaceRole{
		ID: ids.New("wrl"), OrgID: orgID, Mode: "live", Name: "Finance", CreatedBy: "act_x", Members: []string{finance},
	})
	if err != nil {
		t.Fatal(err)
	}
	route := &storage.ApprovalRouteRecord{Route: shadway.ApprovalRoute{
		Assignee: shadway.Assignee{Kind: shadway.AssigneeRole, Ref: role.ID},
		Backup:   &shadway.Assignee{Kind: shadway.AssigneePerson, Ref: backup}, NotifyAfter: time.Hour,
	}}
	escalated := *route
	at := time.Now()
	escalated.EscalatedAt = &at

	cases := []struct {
		name    string
		decider Decider
		route   *storage.ApprovalRouteRecord
		wantOK  bool
	}{
		{name: "unrouted, anyone", decider: Decider{UserID: stranger}, route: nil, wantOK: true},
		{name: "role member", decider: Decider{UserID: finance}, route: route, wantOK: true},
		{name: "not in the role", decider: Decider{UserID: lead}, route: route, wantOK: false},
		{name: "backup before escalation", decider: Decider{UserID: backup}, route: route, wantOK: false},
		{name: "backup after escalation", decider: Decider{UserID: backup}, route: &escalated, wantOK: true},
		{name: "stranger after escalation", decider: Decider{UserID: stranger}, route: &escalated, wantOK: false},
		{name: "admin", decider: Decider{UserID: stranger, Admin: true}, route: route, wantOK: true},
		{name: "api key", decider: Decider{ActorID: "act_key"}, route: route, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := mayDecide(ctx, store, orgID, "live", tc.decider, tc.route)
			if tc.wantOK && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.wantOK && !errors.Is(err, ErrNotAssignee) {
				t.Fatalf("err = %v, want ErrNotAssignee", err)
			}
		})
	}

	// Membership is read live and per mode: the same person in test mode is
	// not in the live role.
	if err := mayDecide(ctx, store, orgID, "test", Decider{UserID: finance}, route); !errors.Is(err, ErrNotAssignee) {
		t.Fatalf("cross-mode membership: %v", err)
	}
}

func TestApprovalDefaultsFillEmptyRoutingAndCheckRoles(t *testing.T) {
	store, orgID, users := routingWorkspace(t, 1)
	ctx := context.Background()
	routing := NewApprovalRouting(store)
	role, err := store.CreateWorkspaceRole(ctx, storage.NewWorkspaceRole{
		ID: ids.New("wrl"), OrgID: orgID, Mode: "live", Name: "Ops", CreatedBy: "act_x",
	})
	if err != nil {
		t.Fatal(err)
	}

	// No defaults: an authority without routes is left alone.
	a, err := routing.ApplyApprovalDefaults(ctx, orgID, "live", gen.Authority{})
	if err != nil || a.Approval != nil {
		t.Fatalf("no defaults = %+v, %v", a.Approval, err)
	}

	skip := gen.ApprovalRouteRuleOnTimeout("skip")
	timeout := "2h"
	rules := []gen.ApprovalRouteRule{{Assignee: gen.ApprovalAssignee{Kind: "role", Id: role.ID}, Timeout: &timeout, OnTimeout: &skip}}
	if _, err := routing.SetDefaults(ctx, orgID, "live", "act_x", rules); err != nil {
		t.Fatal(err)
	}
	a, err = routing.ApplyApprovalDefaults(ctx, orgID, "live", gen.Authority{})
	if err != nil || a.Approval == nil || a.Approval.Routes == nil || len(*a.Approval.Routes) != 1 {
		t.Fatalf("defaults not applied: %+v, %v", a.Approval, err)
	}
	if got := (*a.Approval.Routes)[0]; got.Assignee.Id != role.ID || *got.Timeout != "2h" || string(*got.OnTimeout) != "skip" {
		t.Fatalf("applied route = %+v", got)
	}

	// The test mode has its own (empty) defaults.
	if a, _ := routing.ApplyApprovalDefaults(ctx, orgID, "test", gen.Authority{}); a.Approval != nil {
		t.Fatal("live defaults leaked into test mode")
	}

	// A mandate's own routes win, and must name roles that exist.
	person := []gen.ApprovalRouteRule{{Assignee: gen.ApprovalAssignee{Kind: "person", Id: users[0]}}}
	own := gen.Authority{Approval: &gen.ApprovalAuthority{Routes: &person}}
	if a, err := routing.ApplyApprovalDefaults(ctx, orgID, "live", own); err != nil || (*a.Approval.Routes)[0].Assignee.Id != users[0] {
		t.Fatalf("own routes = %+v, %v", a.Approval, err)
	}
	missing := []gen.ApprovalRouteRule{{Assignee: gen.ApprovalAssignee{Kind: "role", Id: "wrl_missing"}}}
	_, err = routing.ApplyApprovalDefaults(ctx, orgID, "live", gen.Authority{Approval: &gen.ApprovalAuthority{Routes: &missing}})
	var domainErr *ontology.Error
	if !errors.As(err, &domainErr) || domainErr.Param != "authority.approval.routes[0].assignee" {
		t.Fatalf("missing role = %v", err)
	}
	// A role from the other mode does not exist here either.
	if _, err := routing.SetDefaults(ctx, orgID, "test", "act_x", rules); err == nil {
		t.Fatal("a live role was accepted in test mode")
	}
}
