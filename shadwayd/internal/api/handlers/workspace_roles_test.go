package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

// A role decides who may approve work, so only admins change one. The gate
// runs before the service, so it holds even where roles are not wired.
func TestWorkspaceRoleChangesNeedAnAdmin(t *testing.T) {
	member := reqctx.Principal{OrgID: "org_1", Mode: "live", HumanUserID: "user_1", ActorID: "act_1"}
	ctx := reqctx.WithPrincipal(context.Background(), member)
	server := NewServer(Deps{})
	calls := map[string]func() error{
		"create": func() error {
			_, err := server.CreateWorkspaceRole(ctx, gen.CreateWorkspaceRoleRequestObject{Body: &gen.WorkspaceRoleCreateParams{Name: "Finance"}})
			return err
		},
		"update": func() error {
			_, err := server.UpdateWorkspaceRole(ctx, gen.UpdateWorkspaceRoleRequestObject{})
			return err
		},
		"delete": func() error {
			_, err := server.DeleteWorkspaceRole(ctx, gen.DeleteWorkspaceRoleRequestObject{})
			return err
		},
		"add members": func() error {
			_, err := server.AddWorkspaceRoleMembers(ctx, gen.AddWorkspaceRoleMembersRequestObject{})
			return err
		},
		"remove members": func() error {
			_, err := server.RemoveWorkspaceRoleMembers(ctx, gen.RemoveWorkspaceRoleMembersRequestObject{})
			return err
		},
		"change default routing": func() error {
			_, err := server.UpdateApprovalRouting(ctx, gen.UpdateApprovalRoutingRequestObject{})
			return err
		},
	}
	// Workspace rules are admin-only too; the gate runs once the service is
	// wired, so wire a zero one.
	rulesServer := NewServer(Deps{Rules: &service.WorkspaceRules{}})
	body := &gen.RuleParams{Outcome: gen.RuleOutcome("ask"), Activities: []gen.RuleActivity{"book"}}
	calls["add rule"] = func() error {
		_, err := rulesServer.CreateRule(ctx, gen.CreateRuleRequestObject{Body: body})
		return err
	}
	calls["change rule"] = func() error {
		_, err := rulesServer.UpdateRule(ctx, gen.UpdateRuleRequestObject{Body: body})
		return err
	}
	calls["remove rule"] = func() error {
		_, err := rulesServer.DeleteRule(ctx, gen.DeleteRuleRequestObject{})
		return err
	}
	calls["add company list"] = func() error {
		_, err := rulesServer.CreateCompanyList(ctx, gen.CreateCompanyListRequestObject{Body: &gen.CompanyListParams{Name: "x"}})
		return err
	}
	for name, call := range calls {
		var apiErr *apierror.Error
		if err := call(); !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeAuthorityLimitExceeded {
			t.Errorf("%s: a member was not refused: %v", name, err)
		}
	}

	// Reading roles is open to every member: whoever sets up a job picks who
	// its approvals go to. Unwired, it reports itself unavailable rather than
	// refusing the member.
	var apiErr *apierror.Error
	if _, err := server.ListWorkspaceRoles(ctx, gen.ListWorkspaceRolesRequestObject{}); !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeCapabilityUnavailable {
		t.Errorf("list: %v", err)
	}
}

// A decision from someone the approval is not routed to is an authority
// refusal, not a missing resource or a server error.
func TestNotAssigneeMapsToAnAuthorityRefusal(t *testing.T) {
	for name, mapErr := range map[string]func(error) error{"approval": approvalError, "need": operationError} {
		var apiErr *apierror.Error
		if err := mapErr(service.ErrNotAssignee); !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeAuthorityLimitExceeded {
			t.Errorf("%s: %v", name, err)
		}
	}
}
