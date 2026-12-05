package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrNotAssignee refuses a decision from a person a routed ask is not routed
// to. The handler maps it to a 403-class authority error.
var ErrNotAssignee = errors.New("service: this ask is routed to someone else")

// Decider is who is answering an approval or an approval need.
type Decider struct {
	ActorID string
	// UserID is the person's sign-in user id. It is empty for an API key,
	// which acts for the whole workspace.
	UserID string
	// Admin is a person with the workspace admin role.
	Admin bool
	// Email is set, with no actor or user, for someone outside the workspace
	// answering through their own link.
	Email string
}

// label names the decider in a stored answer or decision.
func (d Decider) label() string {
	if d.ActorID == "" && d.Email != "" {
		return "email:" + d.Email
	}
	return d.ActorID
}

// mayDecide enforces a route's decide permission server-side: the assignee
// from the start, the backup once the ask has escalated, and always a
// workspace admin or an API key. An unrouted ask may be decided by anyone in
// the workspace, as before routing existed.
func mayDecide(ctx context.Context, store *storage.Store, orgID, mode string, d Decider, rec *storage.ApprovalRouteRecord) error {
	if rec == nil || d.UserID == "" || d.Admin {
		return nil
	}
	ok, err := fills(ctx, store, orgID, mode, rec.Route.Assignee, d.UserID)
	if err != nil || ok {
		return err
	}
	if rec.Escalated() && rec.Route.Backup != nil {
		ok, err = fills(ctx, store, orgID, mode, *rec.Route.Backup, d.UserID)
		if err != nil || ok {
			return err
		}
	}
	return ErrNotAssignee
}

func fills(ctx context.Context, store *storage.Store, orgID, mode string, a shadway.Assignee, userID string) (bool, error) {
	switch a.Kind {
	case shadway.AssigneePerson:
		return a.Ref == userID, nil
	case shadway.AssigneeRole:
		return store.IsWorkspaceRoleMember(ctx, a.Ref, orgID, mode, userID)
	default:
		return false, nil
	}
}

// ApprovalRouting owns a workspace's default routing and checks that the
// people and roles a route names exist.
type ApprovalRouting struct {
	store *storage.Store
}

// NewApprovalRouting builds the routing use-cases.
func NewApprovalRouting(store *storage.Store) *ApprovalRouting {
	return &ApprovalRouting{store: store}
}

// RoutingDefaults is a workspace's default routing in one mode.
type RoutingDefaults struct {
	Routing   shadway.ApprovalRouting
	UpdatedAt *time.Time
}

// Defaults returns the workspace's default routing.
func (s *ApprovalRouting) Defaults(ctx context.Context, orgID, mode string) (RoutingDefaults, error) {
	routing, updated, err := s.store.WorkspaceApprovalRoutes(ctx, orgID, mode)
	if err != nil {
		return RoutingDefaults{}, err
	}
	return RoutingDefaults{Routing: routing, UpdatedAt: updated}, nil
}

// SetDefaults validates and replaces the workspace's default routing.
func (s *ApprovalRouting) SetDefaults(ctx context.Context, orgID, mode, actorID string, rules []gen.ApprovalRouteRule) (RoutingDefaults, error) {
	routing, err := ontology.CompileApprovalRoutes(rules, "routes")
	if err != nil {
		return RoutingDefaults{}, err
	}
	if err := CheckRouteAssignees(ctx, s.store, orgID, mode, routing, "routes"); err != nil {
		return RoutingDefaults{}, err
	}
	updated, err := s.store.PutWorkspaceApprovalRoutes(ctx, orgID, mode, actorID, routing)
	if err != nil {
		return RoutingDefaults{}, err
	}
	return RoutingDefaults{Routing: routing, UpdatedAt: &updated}, nil
}

// ApplyApprovalDefaults gives an authority that names no routes the
// workspace's default routing, and checks that every person and role its
// routes name exists in the workspace and mode. The mandate service calls it
// for every created, configured, amended or reopened authority, so the
// routing is signed into the mandate and later changes to the defaults never
// reroute work already running.
func (s *ApprovalRouting) ApplyApprovalDefaults(ctx context.Context, orgID, mode string, a gen.Authority) (gen.Authority, error) {
	a = withRuleIDs(a)
	if a.Approval == nil || a.Approval.Routes == nil || len(*a.Approval.Routes) == 0 {
		defaults, _, err := s.store.WorkspaceApprovalRoutes(ctx, orgID, mode)
		if err != nil {
			return gen.Authority{}, err
		}
		if len(defaults.Routes) == 0 {
			return a, nil
		}
		approval := gen.ApprovalAuthority{}
		if a.Approval != nil {
			approval = *a.Approval
		}
		routes := ontology.ApprovalRoutesView(defaults)
		approval.Routes = &routes
		a.Approval = &approval
		// Defaults were checked when saved; a role deleted since then is
		// caught below like any other.
	}
	routing, err := ontology.CompileApprovalRoutes(*a.Approval.Routes, "authority.approval.routes")
	if err != nil {
		return gen.Authority{}, err
	}
	if err := CheckRouteAssignees(ctx, s.store, orgID, mode, routing, "authority.approval.routes"); err != nil {
		return gen.Authority{}, err
	}
	return a, nil
}

// CheckRouteAssignees refuses routing that names a role that does not exist
// in the workspace and mode. A person is checked when the routing is used,
// because people join through the identity provider.
func CheckRouteAssignees(ctx context.Context, store *storage.Store, orgID, mode string, routing shadway.ApprovalRouting, param string) error {
	for i, route := range routing.Routes {
		for _, named := range []struct {
			field string
			a     *shadway.Assignee
		}{{"assignee", &route.Assignee}, {"backup", route.Backup}} {
			field, a := named.field, named.a
			if a == nil || a.Kind != shadway.AssigneeRole {
				continue
			}
			if _, err := store.GetWorkspaceRole(ctx, a.Ref, orgID, mode); err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					return &ontology.Error{
						Code: ontology.CodeInvalidParameter, Param: fmt.Sprintf("%s[%d].%s", param, i, field),
						Msg: fmt.Sprintf("no workspace role %q", a.Ref),
					}
				}
				return err
			}
		}
	}
	return nil
}

// withRuleIDs gives every autonomy rule a mandate names without an id one,
// so each keeps its identity across amendments. A workspace's own rules are
// never copied in: the runtime reads them live on every change.
func withRuleIDs(a gen.Authority) gen.Authority {
	if a.Approval == nil || a.Approval.Autonomy == nil {
		return a
	}
	approval := *a.Approval
	specs := slices.Clone(*approval.Autonomy)
	for i := range specs {
		if specs[i].Id == nil {
			id := ids.New("aur")
			specs[i].Id = &id
		}
	}
	approval.Autonomy = &specs
	a.Approval = &approval
	return a
}
