package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// A member's own session reaches the API directly now, so the workspace-wide
// changes the dashboard reserves for admins must be refused here, before any
// service runs.
func TestWorkspaceChangesNeedAnAdmin(t *testing.T) {
	member := reqctx.Principal{OrgID: "org_1", Mode: "live", HumanUserID: "user_1", ActorID: "act_1"}
	ctx := reqctx.WithPrincipal(context.Background(), member)
	server := NewServer(Deps{})
	name := "Renamed"
	calls := map[string]func() error{
		"rename": func() error {
			_, err := server.UpdateOrganization(ctx, gen.UpdateOrganizationRequestObject{Body: &gen.UpdateOrganizationJSONRequestBody{Name: &name}})
			return err
		},
		"add webhook": func() error {
			_, err := server.CreateWebhookEndpoint(ctx, gen.CreateWebhookEndpointRequestObject{})
			return err
		},
		"delete webhook": func() error {
			_, err := server.DeleteWebhookEndpoint(ctx, gen.DeleteWebhookEndpointRequestObject{})
			return err
		},
		"rotate webhook": func() error {
			_, err := server.RotateWebhookEndpointSecret(ctx, gen.RotateWebhookEndpointSecretRequestObject{})
			return err
		},
		"delete vault value": func() error {
			_, err := server.DeleteProtectedValue(ctx, gen.DeleteProtectedValueRequestObject{})
			return err
		},
		"add vault permission": func() error {
			_, err := server.CreateConsentRule(ctx, gen.CreateConsentRuleRequestObject{})
			return err
		},
		"remove vault permission": func() error {
			_, err := server.RevokeConsentRule(ctx, gen.RevokeConsentRuleRequestObject{})
			return err
		},
	}
	for name, call := range calls {
		var apiErr *apierror.Error
		if err := call(); !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeAuthorityLimitExceeded {
			t.Errorf("%s: a member was not refused: %v", name, err)
		}
	}
}

func TestAdminsAndKeysPassTheWorkspaceGate(t *testing.T) {
	for name, p := range map[string]reqctx.Principal{
		"admin":   {HumanUserID: "user_1", OrgAdmin: true},
		"api key": {APIKeyID: "key_1"},
	} {
		if err := requireWorkspaceAdmin(p, "rename the workspace"); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
}
