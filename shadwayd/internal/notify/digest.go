package notify

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	// digestBatch bounds how many people one pass mails.
	digestBatch = 100
	// digestLease outlasts one digest's lookups and send with margin.
	digestLease = 5 * time.Minute
	// maxDigestGroups keeps a digest short enough to read on a phone.
	maxDigestGroups = 10
)

// DigestStore is the slice of storage the daily digest reads and settles.
type DigestStore interface {
	DigestSubscribers(ctx context.Context, day, now time.Time, limit int32) ([]storage.DigestSubscriber, error)
	ClaimApprovalDigest(ctx context.Context, orgID, userID string, day, now, leaseUntil time.Time) (bool, int, error)
	SettleApprovalDigest(ctx context.Context, orgID, userID string, day time.Time, status string, approvals int, detail string) error
	PendingApprovalsFor(ctx context.Context, orgID, userID string) ([]storage.DigestApproval, error)
}

// DigestGroup is similar asks in one digest: the same action to the same
// counterparty, which a person can usually decide together.
type DigestGroup struct {
	Capability   string
	Counterparty string
	ApprovalIDs  []string
	Oldest       time.Time
}

// DigestContent is what a daily digest says. Like an approval email it names
// actions and counterparty domains, never an action's arguments.
type DigestContent struct {
	Workspace string
	Total     int
	Groups    []DigestGroup
}

// GroupApprovals groups approvals by action and counterparty, largest group
// first. The counterparty is the domain of the first address the action
// reaches, so "three invoices to acme.com" read as one decision.
func GroupApprovals(approvals []storage.DigestApproval) []DigestGroup {
	index := make(map[[2]string]int, len(approvals))
	var groups []DigestGroup
	for _, a := range approvals {
		key := [2]string{a.Capability, counterparty(a.Audience)}
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, DigestGroup{Capability: key[0], Counterparty: key[1], Oldest: a.RequestedAt})
		}
		groups[i].ApprovalIDs = append(groups[i].ApprovalIDs, a.ID)
		if a.RequestedAt.Before(groups[i].Oldest) {
			groups[i].Oldest = a.RequestedAt
		}
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if len(groups[i].ApprovalIDs) != len(groups[j].ApprovalIDs) {
			return len(groups[i].ApprovalIDs) > len(groups[j].ApprovalIDs)
		}
		return groups[i].Oldest.Before(groups[j].Oldest)
	})
	return groups
}

// counterparty is the lower-cased domain of an email address, or the address
// itself (a phone number, a site) when it has no domain.
func counterparty(audience []string) string {
	if len(audience) == 0 {
		return ""
	}
	first := strings.ToLower(strings.TrimSpace(audience[0]))
	if _, domain, ok := strings.Cut(first, "@"); ok {
		return domain
	}
	return first
}

// RenderApprovalDigest renders the daily digest. Each group links to the
// dashboard's Needs you list filtered to exactly that group's approvals,
// where they can be approved together; every approval is still decided on
// its own route.
func RenderApprovalDigest(appBaseURL string, c DigestContent) Message {
	groups := c.Groups
	if len(groups) > maxDigestGroups {
		groups = groups[:maxDigestGroups]
	}
	var links []link
	for _, g := range groups {
		label := strconv.Itoa(len(g.ApprovalIDs)) + " × " + nonEmpty(g.Capability, "action")
		if g.Counterparty != "" {
			label += " for " + g.Counterparty
		}
		links = append(links, link{
			Label: label,
			URL:   appBaseURL + "/needs-you?approvals=" + url.QueryEscape(strings.Join(g.ApprovalIDs, ",")),
		})
	}
	headline := strconv.Itoa(c.Total) + " approvals are waiting on you."
	if c.Total == 1 {
		headline = "1 approval is waiting on you."
	}
	if len(c.Groups) > len(groups) {
		headline += " The largest groups are below; the rest are in Needs you."
	}
	return render(email{
		Subject:     "Waiting on you in " + oneLine(c.Workspace, 60) + ": " + strconv.Itoa(c.Total) + " approvals",
		Lead:        "Your daily summary for " + c.Workspace + ".",
		Headline:    headline,
		Links:       links,
		ActionLabel: "Open Needs you",
		ActionURL:   appBaseURL + "/needs-you",
		Reason:      "You get this because the daily approval digest is on for " + c.Workspace + ".",
		SettingsURL: appBaseURL + "/settings/notifications",
	})
}

func nonEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// sendDigests mails today's digest to everyone due it, once per person per
// UTC day, and only after the configured hour. A person with nothing waiting
// is settled as skipped without an email.
func (l *ApprovalLoop) sendDigests(ctx context.Context) {
	if l.cfg.Digests == nil {
		return
	}
	now := l.cfg.Clock.Now().UTC()
	if now.Hour() < l.cfg.DigestHourUTC {
		return
	}
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	people, err := l.cfg.Digests.DigestSubscribers(ctx, day, now, digestBatch)
	if err != nil {
		if ctx.Err() == nil {
			l.cfg.Logger.Warn("notify: list digest subscribers", "err", err)
		}
		return
	}
	for _, p := range people {
		if ctx.Err() != nil {
			return
		}
		l.sendDigest(ctx, p, day, now)
	}
}

func (l *ApprovalLoop) sendDigest(ctx context.Context, p storage.DigestSubscriber, day, now time.Time) {
	claimed, attempts, err := l.cfg.Digests.ClaimApprovalDigest(ctx, p.OrgID, p.UserID, day, now, now.Add(digestLease))
	if err != nil || !claimed {
		if err != nil && ctx.Err() == nil {
			l.cfg.Logger.Warn("notify: claim digest", "err", err)
		}
		return
	}
	status, count, detail := l.deliverDigest(ctx, p, day, attempts)
	if status == storage.DigestClaimed {
		// A retryable failure: leave the claim to lapse so a later pass
		// retries it.
		l.cfg.Logger.Warn("notify: digest will retry", "org", p.OrgID, "detail", detail)
		return
	}
	if err := l.cfg.Digests.SettleApprovalDigest(ctx, p.OrgID, p.UserID, day, status, count, detail); err != nil && ctx.Err() == nil {
		l.cfg.Logger.Warn("notify: settle digest", "err", err)
	}
}

// deliverDigest builds and sends one digest. It returns DigestClaimed for a
// failure worth retrying.
func (l *ApprovalLoop) deliverDigest(ctx context.Context, p storage.DigestSubscriber, day time.Time, attempts int) (string, int, string) {
	approvals, err := l.cfg.Digests.PendingApprovalsFor(ctx, p.OrgID, p.UserID)
	if err != nil {
		return retryOrFail(attempts, fmt.Errorf("list approvals: %w", err))
	}
	if len(approvals) == 0 {
		return storage.DigestSkipped, 0, "nothing waiting"
	}
	if !l.emailConfigured() {
		return storage.DigestSkipped, len(approvals), "email is not configured on this deployment"
	}
	member, err := l.cfg.Members.IsMember(ctx, p.OrgID, p.UserID)
	if err != nil {
		return retryOrFail(attempts, fmt.Errorf("check membership: %w", err))
	}
	if !member {
		return storage.DigestSkipped, len(approvals), "no longer a member of the workspace"
	}
	address, err := l.cfg.Emails.Email(ctx, p.UserID)
	if errors.Is(err, ErrNoEmail) {
		return storage.DigestSkipped, len(approvals), "no verified email address"
	}
	if err != nil {
		return retryOrFail(attempts, fmt.Errorf("look up email: %w", err))
	}
	message := RenderApprovalDigest(l.cfg.AppBaseURL, DigestContent{
		Workspace: p.OrgName, Total: len(approvals), Groups: GroupApprovals(approvals),
	})
	message.To = address
	message.IdempotencyKey = "digest:" + p.OrgID + ":" + p.UserID + ":" + day.Format("2006-01-02")
	if err := l.cfg.Sender.Send(ctx, message); err != nil {
		return retryOrFail(attempts, fmt.Errorf("send: %w", err))
	}
	return storage.DigestSent, len(approvals), ""
}

func retryOrFail(attempts int, err error) (string, int, string) {
	if attempts >= maxAttempts {
		return storage.DigestFailed, 0, err.Error()
	}
	return storage.DigestClaimed, 0, err.Error()
}

func (l *ApprovalLoop) emailConfigured() bool {
	return l.cfg.Sender != nil && l.cfg.Emails != nil && l.cfg.Members != nil && l.cfg.AppBaseURL != ""
}
