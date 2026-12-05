package app

import (
	"context"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/middleware"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

type planRequestStore interface {
	AdmitPlanRequest(context.Context, string) (admission.Decision, error)
}

type planEdgeAdmission struct {
	plans       planRequestStore
	operational middleware.EdgeAdmitter
}

var _ middleware.EdgeAdmitter = (*planEdgeAdmission)(nil)

func (a *planEdgeAdmission) AdmitEdge(ctx context.Context, request admission.Request) (admission.Decision, error) {
	// Plan request ceilings price API traffic. A person using the dashboard
	// sends a burst per page (Sandbox allows 10 a second), and counting it
	// would time the app out for its own customers. Operational limits still
	// cap sessions, so a runaway browser can't flood the platform.
	if p, ok := reqctx.PrincipalFrom(ctx); ok && p.HumanUserID != "" && p.APIKeyID == "" {
		if a.operational == nil {
			return admission.Decision{Verdict: admission.VerdictAllow}, nil
		}
		return a.operational.AdmitEdge(ctx, request)
	}
	decision, err := a.plans.AdmitPlanRequest(ctx, request.OrgID)
	if err != nil {
		return admission.Decision{}, fmt.Errorf("%w: %v", admission.ErrPlanAdmissionUnavailable, err)
	}
	if decision.Verdict != admission.VerdictAllow || a.operational == nil {
		return decision, nil
	}
	return a.operational.AdmitEdge(ctx, request)
}
