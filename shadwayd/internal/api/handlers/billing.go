package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// noStore keeps hosted-session URLs, which are bearer secrets, out of caches.
var noStore = "no-store"

func (s *Server) GetBillingAccount(ctx context.Context, _ gen.GetBillingAccountRequestObject) (gen.GetBillingAccountResponseObject, error) {
	actor, err := s.billingActor(ctx)
	if err != nil {
		return nil, err
	}
	if s.billing == nil {
		return nil, billingError(service.ErrBillingUnavailable)
	}
	view, err := s.billing.Account(ctx, actor)
	if err != nil {
		return nil, billingError(err)
	}
	out := gen.GetBillingAccount200JSONResponse{
		Status:           gen.BillingAccountStatus(view.Status),
		PaymentMethod:    view.PaymentMethod,
		CurrentPeriodEnd: view.PeriodEndsAt,
		DataAsOf:         view.SyncedAt,
	}
	if view.Plan != "" {
		plan := gen.BillingAccountPlan(view.Plan)
		out.Plan = &plan
	}
	if dollars, ok := service.FormatCents(view.BalanceCents); ok && view.BalanceCents != "" {
		out.Balance = &gen.BillingBalance{Amount: dollars, Currency: gen.BillingBalanceCurrencyUSD}
	}
	if view.ScheduledAt != nil {
		out.ScheduledPlanChange = &gen.BillingScheduledPlan{Plan: gen.BillingScheduledPlanPlan(view.ScheduledPlan), EffectiveAt: *view.ScheduledAt}
	}
	return out, nil
}

func (s *Server) CreateBillingPlanChange(ctx context.Context, req gen.CreateBillingPlanChangeRequestObject) (gen.CreateBillingPlanChangeResponseObject, error) {
	actor, err := s.billingActor(ctx)
	if err != nil {
		return nil, err
	}
	if s.billing == nil {
		return nil, billingError(service.ErrBillingUnavailable)
	}
	if req.Body == nil {
		return nil, billingError(service.ErrBillingInput)
	}
	change, err := s.billing.ChangePlan(ctx, actor, req.Params.IdempotencyKey, billing.Plan(req.Body.Plan))
	if err != nil {
		return nil, billingError(err)
	}
	return gen.CreateBillingPlanChange200JSONResponse(planChangeView(change)), nil
}

func (s *Server) GetBillingPlanChange(ctx context.Context, req gen.GetBillingPlanChangeRequestObject) (gen.GetBillingPlanChangeResponseObject, error) {
	actor, err := s.billingActor(ctx)
	if err != nil {
		return nil, err
	}
	if s.billing == nil {
		return nil, billingError(service.ErrBillingUnavailable)
	}
	change, err := s.billing.GetPlanChange(ctx, actor, req.Id)
	if err != nil {
		return nil, billingError(err)
	}
	return gen.GetBillingPlanChange200JSONResponse(planChangeView(change)), nil
}

func (s *Server) CreateBillingTopup(ctx context.Context, req gen.CreateBillingTopupRequestObject) (gen.CreateBillingTopupResponseObject, error) {
	actor, err := s.billingActor(ctx)
	if err != nil {
		return nil, err
	}
	if s.billing == nil {
		return nil, billingError(service.ErrBillingUnavailable)
	}
	if req.Body == nil {
		return nil, billingError(service.ErrBillingInput)
	}
	cents, ok := parseCents(req.Body.Amount)
	if !ok || req.Body.Currency != gen.BillingMoneyCurrencyUSD {
		return nil, billingError(service.ErrBillingInput)
	}
	topUp, err := s.billing.TopUp(ctx, actor, req.Params.IdempotencyKey, cents)
	if err != nil {
		return nil, billingError(err)
	}
	return gen.CreateBillingTopup202JSONResponse(topUpView(topUp)), nil
}

func (s *Server) GetBillingTopup(ctx context.Context, req gen.GetBillingTopupRequestObject) (gen.GetBillingTopupResponseObject, error) {
	actor, err := s.billingActor(ctx)
	if err != nil {
		return nil, err
	}
	if s.billing == nil {
		return nil, billingError(service.ErrBillingUnavailable)
	}
	topUp, err := s.billing.GetTopUp(ctx, actor, req.Id)
	if err != nil {
		return nil, billingError(err)
	}
	return gen.GetBillingTopup200JSONResponse(topUpView(topUp)), nil
}

func (s *Server) CreateBillingPaymentSession(ctx context.Context, _ gen.CreateBillingPaymentSessionRequestObject) (gen.CreateBillingPaymentSessionResponseObject, error) {
	actor, err := s.billingActor(ctx)
	if err != nil {
		return nil, err
	}
	if s.billing == nil {
		return nil, billingError(service.ErrBillingUnavailable)
	}
	session, err := s.billing.PaymentSession(ctx, actor)
	if err != nil {
		return nil, billingError(err)
	}
	return gen.CreateBillingPaymentSession201JSONResponse{
		Body:    gen.BillingPaymentSession{Url: session.URL, Kind: gen.BillingPaymentSessionKind(session.Kind)},
		Headers: gen.CreateBillingPaymentSession201ResponseHeaders{CacheControl: &noStore},
	}, nil
}

func (s *Server) CreateBillingDashboardSession(ctx context.Context, req gen.CreateBillingDashboardSessionRequestObject) (gen.CreateBillingDashboardSessionResponseObject, error) {
	actor, err := s.billingActor(ctx)
	if err != nil {
		return nil, err
	}
	if s.billing == nil {
		return nil, billingError(service.ErrBillingUnavailable)
	}
	if req.Body == nil {
		return nil, billingError(service.ErrBillingInput)
	}
	url, err := s.billing.DashboardURL(ctx, actor, billing.DashboardView(req.Body.View))
	if err != nil {
		return nil, billingError(err)
	}
	return gen.CreateBillingDashboardSession201JSONResponse{
		Body:    gen.BillingDashboardSession{Url: url},
		Headers: gen.CreateBillingDashboardSession201ResponseHeaders{CacheControl: &noStore},
	}, nil
}

// billingActor requires a verified human with billing-management permission
// acting in live mode. Machine API keys never manage billing.
func (s *Server) billingActor(ctx context.Context) (service.BillingActor, error) {
	p, err := principal(ctx)
	if err != nil {
		return service.BillingActor{}, err
	}
	if p.HumanUserID == "" || !p.BillingAdmin {
		return service.BillingActor{}, billingError(service.ErrBillingPermission)
	}
	if p.Mode != "live" {
		return service.BillingActor{}, billingError(service.ErrLiveModeRequired)
	}
	return service.BillingActor{OrgID: p.OrgID, UserID: p.HumanUserID, Mode: p.Mode, CanManage: p.BillingAdmin}, nil
}

func planChangeView(change service.PlanChangeView) gen.BillingPlanChange {
	out := gen.BillingPlanChange{
		Id: change.ID, Plan: gen.BillingPlanChangePlan(change.Plan), Status: gen.BillingPlanChangeStatus(change.Status),
		EffectiveAt: change.EffectiveAt, CreatedAt: change.CreatedAt,
	}
	if change.Error != "" {
		code := gen.BillingPlanChangeError(change.Error)
		out.Error = &code
	}
	return out
}

func topUpView(topUp service.TopUpView) gen.BillingTopup {
	return gen.BillingTopup{
		Id: topUp.ID, Status: gen.BillingTopupStatus(topUp.Status), CreatedAt: topUp.CreatedAt,
		Amount: gen.BillingMoney{Amount: fmt.Sprintf("%d.%02d", topUp.AmountCents/100, topUp.AmountCents%100), Currency: gen.BillingMoneyCurrencyUSD},
	}
}

// parseCents reads a validated "123" or "123.4" or "123.45" dollar string
// without floating point.
func parseCents(amount string) (int64, bool) {
	whole, frac, _ := strings.Cut(amount, ".")
	if whole == "" || len(whole) > 12 || len(frac) > 2 {
		return 0, false
	}
	frac += strings.Repeat("0", 2-len(frac))
	var cents int64
	for _, c := range whole + frac {
		if c < '0' || c > '9' {
			return 0, false
		}
		cents = cents*10 + int64(c-'0')
	}
	return cents, true
}

func billingError(err error) error {
	switch {
	case errors.Is(err, service.ErrBillingPermission):
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "A verified human session with billing-management permission is required.")
	case errors.Is(err, service.ErrLiveModeRequired):
		return apierror.New(apierror.CodeLivemodeMismatch, "Billing is available only in live mode.")
	case errors.Is(err, service.ErrBillingUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Billing is not configured on this deployment.")
	case errors.Is(err, service.ErrBillingInput):
		return apierror.New(apierror.CodeInvalidParameter, "Check the plan, view or amount (25.00 to 10000.00 USD) and supply an idempotency key of 8 to 255 characters.")
	case errors.Is(err, service.ErrPaymentMethodRequired):
		return apierror.New(apierror.CodePaymentRequired, "Save a card first: open a payment session and complete Stripe Checkout.")
	case errors.Is(err, service.ErrBillingNotEnrolled):
		return apierror.New(apierror.CodeInvalidState, "Choose a plan first.")
	case errors.Is(err, service.ErrPurchasesNotIncluded):
		return apierror.New(apierror.CodeInvalidState, "Top-ups are available on the Developer and Scale plans.")
	case errors.Is(err, service.ErrPlanChangeScheduled):
		return apierror.New(apierror.CodeInvalidState, "A plan change is already scheduled. Wait for it to take effect before requesting another.")
	case errors.Is(err, service.ErrPlanChangeExpired):
		return apierror.New(apierror.CodeInvalidState, "This plan change was interrupted and has expired. Check the current plan, then send a new request with a new idempotency key.")
	case errors.Is(err, service.ErrBillingRequestConflict):
		return apierror.New(apierror.CodeIdempotencyKeyReused, "This idempotency key was used for a different request.")
	case errors.Is(err, storage.ErrBillingBusy):
		return apierror.New(apierror.CodeRequestInFlight, "Another billing change is still in progress. Check its status, then try again.").WithRetryAfter(5 * time.Second)
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such billing resource.")
	default:
		return apierror.Internal(err)
	}
}
