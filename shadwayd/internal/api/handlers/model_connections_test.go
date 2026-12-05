package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

func TestModelConnectionHandlersRequireAuthorizedHumans(t *testing.T) {
	server := NewServer(Deps{})
	for _, p := range []reqctx.Principal{{OrgID: "org", APIKeyID: "key", BillingAdmin: true}, {OrgID: "org", HumanUserID: "human"}} {
		ctx := reqctx.WithPrincipal(context.Background(), p)
		_, listErr := server.ListModelConnections(ctx, gen.ListModelConnectionsRequestObject{})
		_, createErr := server.CreateModelConnection(ctx, gen.CreateModelConnectionRequestObject{})
		_, rotateErr := server.RotateModelConnection(ctx, gen.RotateModelConnectionRequestObject{})
		_, revokeErr := server.RevokeModelConnection(ctx, gen.RevokeModelConnectionRequestObject{})
		for _, err := range []error{listErr, createErr, rotateErr, revokeErr} {
			var apiErr *apierror.Error
			if !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeAuthorityLimitExceeded {
				t.Fatalf("permission error: %v", err)
			}
		}
	}
}
