package notify

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// testInterval is how often one person may send themselves a test email. It
// keeps the endpoint from being a way to mail someone repeatedly.
const testInterval = time.Minute

var (
	// ErrEmailUnavailable means this deployment cannot send email.
	ErrEmailUnavailable = errors.New("notify: email is not configured")
	// ErrRateLimited means the person sent a test email too recently.
	ErrRateLimited = errors.New("notify: test email sent too recently")
	// ErrSendFailed means the email provider did not accept the test email.
	ErrSendFailed = errors.New("notify: email provider rejected the send")
)

// InputError is a preference the caller must fix.
type InputError struct {
	Param   string
	Message string
}

func (e *InputError) Error() string { return e.Message }

// PreferenceStore is the slice of storage the preferences API needs.
type PreferenceStore interface {
	NotificationPreferences(ctx context.Context, orgID, userID string) (storage.NotificationPreferences, error)
	PutNotificationPreferences(ctx context.Context, orgID, userID string, p storage.NotificationPreferences) (storage.NotificationPreferences, error)
	ReserveNotificationTest(ctx context.Context, orgID, userID string, now time.Time, interval time.Duration) (bool, error)
	GetOrganization(ctx context.Context, id string) (storage.Organization, error)
}

// ServiceConfig wires a Service. Sender and Emails may be nil on a deployment
// without email; preferences still save, and test sends report unavailable.
type ServiceConfig struct {
	Store      PreferenceStore
	Sender     Sender
	Emails     EmailResolver
	AppBaseURL string
	Now        func() time.Time
}

// Service reads and writes one person's preferences and sends test emails.
type Service struct {
	cfg ServiceConfig
}

// NewService returns a preferences service.
func NewService(cfg ServiceConfig) *Service {
	return &Service{cfg: cfg}
}

// Settings is a person's preferences as the API shows them.
type Settings struct {
	Preferences
	// Email is the verified address emails go to, or "" when there is none or
	// it could not be looked up.
	Email string
	// UpdatedAt is nil until the person saves preferences.
	UpdatedAt *time.Time
}

// Get returns the person's preferences, falling back to the defaults.
func (s *Service) Get(ctx context.Context, orgID, userID string) (Settings, error) {
	stored, err := s.cfg.Store.NotificationPreferences(ctx, orgID, userID)
	if errors.Is(err, storage.ErrNotFound) {
		return Settings{Preferences: DefaultPreferences(), Email: s.displayEmail(ctx, userID)}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	return s.settings(ctx, userID, stored), nil
}

// Update replaces the person's preferences.
func (s *Service) Update(ctx context.Context, orgID, userID string, p Preferences) (Settings, error) {
	for _, field := range []struct {
		param string
		level Level
	}{{"approvals", p.Approvals}, {"task_finished", p.TaskFinished}, {"task_failed", p.TaskFailed}} {
		if !field.level.Valid() {
			return Settings{}, &InputError{Param: field.param, Message: fmt.Sprintf("%s must be one of mine, all or off.", field.param)}
		}
	}
	switch p.ApprovalDigest {
	case DigestOff, DigestDaily:
	case "":
		// An update that predates digests keeps the person's saved choice.
		current, err := s.Get(ctx, orgID, userID)
		if err != nil {
			return Settings{}, err
		}
		p.ApprovalDigest = current.ApprovalDigest
	default:
		return Settings{}, &InputError{Param: "approval_digest", Message: "approval_digest must be off or daily."}
	}
	stored, err := s.cfg.Store.PutNotificationPreferences(ctx, orgID, userID, storage.NotificationPreferences{
		Approvals: string(p.Approvals), TaskFinished: string(p.TaskFinished), TaskFailed: string(p.TaskFailed),
		ApprovalDigest: string(p.ApprovalDigest),
	})
	if err != nil {
		return Settings{}, err
	}
	return s.settings(ctx, userID, stored), nil
}

// SendTest sends the person a sample approval email now and returns the
// address it went to.
func (s *Service) SendTest(ctx context.Context, orgID, userID string) (string, error) {
	if s.cfg.Sender == nil || s.cfg.Emails == nil || s.cfg.AppBaseURL == "" {
		return "", ErrEmailUnavailable
	}
	address, err := s.cfg.Emails.Email(ctx, userID)
	if err != nil {
		return "", err
	}
	org, err := s.cfg.Store.GetOrganization(ctx, orgID)
	if err != nil {
		return "", err
	}
	// Reserve only after the checks that can fail on the caller's side, so a
	// person without an address is not also locked out for a minute.
	ok, err := s.cfg.Store.ReserveNotificationTest(ctx, orgID, userID, s.cfg.Now().UTC(), testInterval)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrRateLimited
	}
	expires := s.cfg.Now().UTC().Add(24 * time.Hour)
	message := RenderApproval(s.cfg.AppBaseURL, ApprovalContent{
		Workspace:   org.Name,
		Question:    "Can the agent send the weekly summary to the team?",
		Capability:  "email.send",
		Consequence: "Sends one email from your workspace.",
		ExpiresAt:   &expires,
	})
	message.Subject = "[Test] " + message.Subject
	message.To = address
	message.IdempotencyKey = ids.New("ntt")
	if err := s.cfg.Sender.Send(ctx, message); err != nil {
		return "", fmt.Errorf("%w: %w", ErrSendFailed, err)
	}
	return address, nil
}

func (s *Service) settings(ctx context.Context, userID string, stored storage.NotificationPreferences) Settings {
	updated := stored.UpdatedAt
	return Settings{
		Preferences: Preferences{
			Approvals: Level(stored.Approvals), TaskFinished: Level(stored.TaskFinished), TaskFailed: Level(stored.TaskFailed),
			ApprovalDigest: Digest(stored.ApprovalDigest),
		},
		Email:     s.displayEmail(ctx, userID),
		UpdatedAt: &updated,
	}
}

// displayEmail is best effort: the settings page should still load when the
// identity provider is slow or down, it just cannot show the address.
func (s *Service) displayEmail(ctx context.Context, userID string) string {
	if s.cfg.Emails == nil {
		return ""
	}
	email, err := s.cfg.Emails.Email(ctx, userID)
	if err != nil {
		return ""
	}
	return email
}
