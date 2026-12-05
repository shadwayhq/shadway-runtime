package app

import (
	"context"
	"errors"
	"sync"
	"time"

	clerkauth "github.com/shadwayhq/shadway-runtime/shadwayd/auth/clerk"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/notify"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

// notificationEmailTTL is how long a looked-up address is reused. Short
// enough that a person who changes their primary email stops getting mail at
// the old one within minutes.
const notificationEmailTTL = 5 * time.Minute

// notificationEmail builds the sender and address lookup that the preferences
// API and the dispatcher share, so one process keeps one address cache.
// Either is nil when its configuration is missing, which callers treat as
// "email off" rather than an error: a local deployment runs without Resend
// or Clerk.
func notificationEmail(cfg config.Config, now func() time.Time) (notify.Sender, notify.EmailResolver) {
	var sender notify.Sender
	key := cfg.NotificationsResendAPIKey
	if key == "" {
		key = cfg.ResendAPIKey
	}
	// Assign only a non-nil pointer, or the interface would be non-nil and
	// the dispatcher would try to send through a nil sender.
	if s := notify.NewResendSender(key, cfg.NotificationsEmailFrom); s != nil {
		sender = s
	}
	var emails notify.EmailResolver
	if cfg.ClerkSecretKey != "" {
		emails = notify.NewCachedEmails(
			func(ctx context.Context, userID string) (string, error) {
				return clerkauth.VerifiedPrimaryEmail(ctx, cfg.ClerkSecretKey, userID)
			},
			func(err error) bool { return errors.Is(err, sessionauth.ErrEmailUnverified) },
			notificationEmailTTL, now,
		)
	}
	return sender, emails
}

// clerkMembers answers MembershipChecker from Clerk, which stays the source of
// truth for who belongs to a workspace.
type clerkMembers struct {
	secret string
	orgs   interface {
		ExternalOrganizationID(ctx context.Context, provider, orgID string) (string, error)
	}
}

var _ notify.MembershipChecker = (*clerkMembers)(nil)

func (m *clerkMembers) IsMember(ctx context.Context, orgID, userID string) (bool, error) {
	external, err := m.orgs.ExternalOrganizationID(ctx, "clerk", orgID)
	// A workspace not bound to a Clerk organization has no Clerk members.
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return clerkauth.OrganizationMember(ctx, m.secret, external, userID)
}

// notificationMembers is nil without a Clerk secret, which keeps the
// dispatcher from sending at all rather than sending unchecked.
func notificationMembers(cfg config.Config, store *storage.Store) notify.MembershipChecker {
	if cfg.ClerkSecretKey == "" {
		return nil
	}
	return &clerkMembers{secret: cfg.ClerkSecretKey, orgs: store}
}

// linkMembers is the membership check answer links run before answering.
// It returns a nil interface, not a typed nil, when Clerk is not configured.
func linkMembers(cfg config.Config, store *storage.Store) service.Members {
	m := notificationMembers(cfg, store)
	if m == nil {
		return nil
	}
	return m
}

// replyDomain is the domain question emails take replies at, or "" when the
// deployment cannot read them: an email must not invite a reply nobody reads.
func replyDomain(cfg config.Config) string {
	if cfg.ReplyDomain == "" || cfg.ReplyWebhookSecret == "" {
		return ""
	}
	return cfg.ReplyDomain
}

// personNames looks up people's names in Clerk, caching each for ten minutes
// so a burst of emails asks once per person. Nil without a Clerk secret.
func personNames(cfg config.Config, now func() time.Time) func(context.Context, string) (string, error) {
	if cfg.ClerkSecretKey == "" {
		return nil
	}
	type entry struct {
		name    string
		expires time.Time
	}
	var (
		mu    sync.Mutex
		cache = map[string]entry{}
	)
	return func(ctx context.Context, userID string) (string, error) {
		mu.Lock()
		e, ok := cache[userID]
		mu.Unlock()
		if ok && now().Before(e.expires) {
			return e.name, nil
		}
		name, err := clerkauth.FullName(ctx, cfg.ClerkSecretKey, userID)
		if err != nil {
			return "", err
		}
		mu.Lock()
		cache[userID] = entry{name: name, expires: now().Add(10 * time.Minute)}
		mu.Unlock()
		return name, nil
	}
}
