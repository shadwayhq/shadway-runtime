package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/notify"
)

func (s *Server) GetNotificationPreferences(ctx context.Context, _ gen.GetNotificationPreferencesRequestObject) (gen.GetNotificationPreferencesResponseObject, error) {
	p, err := s.notificationPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	settings, err := s.notifications.Get(ctx, p.OrgID, p.HumanUserID)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetNotificationPreferences200JSONResponse(notificationPreferencesView(settings)), nil
}

func (s *Server) UpdateNotificationPreferences(ctx context.Context, req gen.UpdateNotificationPreferencesRequestObject) (gen.UpdateNotificationPreferencesResponseObject, error) {
	p, err := s.notificationPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	prefs := notify.Preferences{
		Approvals:    notify.Level(req.Body.Approvals),
		TaskFinished: notify.Level(req.Body.TaskFinished),
		TaskFailed:   notify.Level(req.Body.TaskFailed),
	}
	if req.Body.ApprovalDigest != nil {
		prefs.ApprovalDigest = notify.DigestOff
		if *req.Body.ApprovalDigest {
			prefs.ApprovalDigest = notify.DigestDaily
		}
	}
	settings, err := s.notifications.Update(ctx, p.OrgID, p.HumanUserID, prefs)
	if err != nil {
		return nil, notificationError(err)
	}
	return gen.UpdateNotificationPreferences200JSONResponse(notificationPreferencesView(settings)), nil
}

func (s *Server) SendTestNotification(ctx context.Context, _ gen.SendTestNotificationRequestObject) (gen.SendTestNotificationResponseObject, error) {
	p, err := s.notificationPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	email, err := s.notifications.SendTest(ctx, p.OrgID, p.HumanUserID)
	if err != nil {
		return nil, notificationError(err)
	}
	return gen.SendTestNotification202JSONResponse{Object: gen.NotificationTestObjectNotificationTest, Email: email}, nil
}

// notificationPrincipal admits only a signed-in person. Preferences are
// keyed by the person, and an API key has no person behind it to key them by.
func (s *Server) notificationPrincipal(ctx context.Context) (reqctx.Principal, error) {
	p, err := principal(ctx)
	if err != nil {
		return reqctx.Principal{}, err
	}
	if p.HumanUserID == "" {
		return reqctx.Principal{}, apierror.New(apierror.CodeAuthorityLimitExceeded,
			"Notification preferences belong to a person. Sign in to the dashboard to manage them; API keys can't read or change them.")
	}
	if s.notifications == nil {
		return reqctx.Principal{}, apierror.New(apierror.CodeCapabilityUnavailable, "Notifications are unavailable on this deployment.")
	}
	return p, nil
}

func notificationPreferencesView(s notify.Settings) gen.NotificationPreferences {
	view := gen.NotificationPreferences{
		Object:       gen.NotificationPreferencesObjectNotificationPreferences,
		Approvals:    gen.NotificationLevel(s.Approvals),
		TaskFinished: gen.NotificationLevel(s.TaskFinished),
		TaskFailed:   gen.NotificationLevel(s.TaskFailed),
		UpdatedAt:    s.UpdatedAt,
	}
	view.ApprovalDigest = s.ApprovalDigest == notify.DigestDaily
	if s.Email != "" {
		email := s.Email
		view.Email = &email
	}
	return view
}

func notificationError(err error) error {
	var input *notify.InputError
	switch {
	case errors.As(err, &input):
		return apierror.New(apierror.CodeInvalidParameter, input.Message).WithParam(input.Param)
	case errors.Is(err, notify.ErrEmailUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Email isn't configured on this deployment, so test emails can't be sent.")
	case errors.Is(err, notify.ErrRateLimited):
		return apierror.New(apierror.CodeRateLimited, "You can send one test email a minute. Try again shortly.")
	case errors.Is(err, notify.ErrNoEmail):
		return apierror.New(apierror.CodeInvalidState, "Your account has no verified email address. Verify one in your profile, then try again.")
	case errors.Is(err, notify.ErrSendFailed):
		return apierror.New(apierror.CodeCapabilityProviderUnavailable, "The email provider didn't accept the test email. Try again later.").WithCause(err)
	default:
		return apierror.Internal(err)
	}
}
