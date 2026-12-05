package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

const (
	// maxConcurrent bounds in-flight sends so a burst (one approval in a large
	// workspace) cannot exhaust the database pool or trip provider limits.
	maxConcurrent = 4
	// maxAttempts is when the dispatcher gives up. With the backoff below the
	// last attempt lands about an hour after the first, past which an approval
	// or task email is stale enough that the dashboard is the better signal.
	maxAttempts = 8
	baseBackoff = 30 * time.Second
	maxBackoff  = 30 * time.Minute
	// leaseDuration outlasts one identity lookup plus one send with margin, so
	// a live attempt is never reclaimed from under itself.
	leaseDuration = 2 * time.Minute
)

// DeliveryStore is the slice of storage the dispatcher drains.
type DeliveryStore interface {
	ClaimNotificationDelivery(ctx context.Context, token string, now, leaseUntil time.Time) (storage.NotificationDelivery, error)
	SettleNotificationDelivery(ctx context.Context, id, token string, outcome storage.NotificationOutcome, now time.Time) error
}

// MembershipChecker reports whether a person still belongs to a workspace.
// Recipients are queued from Shadway's own roster, which keeps people who
// have left, so every send confirms membership with the identity provider.
type MembershipChecker interface {
	IsMember(ctx context.Context, orgID, userID string) (bool, error)
}

// LinkIssuer issues the answer link and reply address a question email
// carries: for a workspace member (userID set) or an outside person (only
// address). replyTo is "" when the deployment reads no replies.
type LinkIssuer interface {
	IssueLink(ctx context.Context, approvalID, orgID, userID, address string) (token, replyTo string, err error)
}

// DispatcherConfig wires a Dispatcher. Sender, Emails and Members may be nil,
// and AppBaseURL empty, on a deployment without email; the dispatcher then
// marks every delivery skipped so the outbox does not grow.
type DispatcherConfig struct {
	Store      DeliveryStore
	Sender     Sender
	Emails     EmailResolver
	Members    MembershipChecker
	AppBaseURL string
	Clock      shadway.Clock
	Logger     *slog.Logger
	// Links issues answer links for question emails. Without it a question
	// is mailed like any approval, pointing at Needs you.
	Links LinkIssuer
	// Names finds a person's name from their sign-in id, for the sender of
	// an outside question. Nil, or no name, sends it under the workspace's.
	Names func(ctx context.Context, userID string) (string, error)
}

// Dispatcher drains the notification outbox in the background.
type Dispatcher struct {
	gate   *workgate.Gate
	cfg    DispatcherConfig
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// NewDispatcher returns a stopped dispatcher; call Start to run it.
func NewDispatcher(cfg DispatcherConfig) *Dispatcher {
	return &Dispatcher{cfg: cfg, done: make(chan struct{})}
}

// Configured reports whether the dispatcher can send email.
func (d *Dispatcher) Configured() bool {
	return d.cfg.Sender != nil && d.cfg.Emails != nil && d.cfg.Members != nil && d.cfg.AppBaseURL != ""
}

// Start runs the dispatch loop until Stop. It is safe to call more than once.
func (d *Dispatcher) Start() {
	d.once.Do(func() {
		if !d.Configured() {
			d.cfg.Logger.Warn("notify: email is not configured; notification deliveries will be skipped",
				"sender", d.cfg.Sender != nil, "emails", d.cfg.Emails != nil, "members", d.cfg.Members != nil, "app_base_url", d.cfg.AppBaseURL != "")
		}
		ctx, cancel := context.WithCancel(context.Background())
		d.cancel = cancel
		go d.loop(ctx)
	})
}

// Stop cancels the loop and waits for in-flight sends to finish.
func (d *Dispatcher) Stop() {
	if d.cancel == nil {
		return
	}
	d.cancel()
	<-d.done
}

func (d *Dispatcher) loop(ctx context.Context) {
	defer close(d.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for len(sem) < cap(sem) {
				delivery, token, ok := d.claim(ctx)
				if !ok {
					break
				}
				sem <- struct{}{}
				wg.Add(1)
				go func() {
					defer func() { <-sem; wg.Done() }()
					d.deliver(ctx, delivery, token)
				}()
			}
		}
	}
}

// drain claims and delivers due rows one at a time until none are left. Tests
// use it to run the dispatcher deterministically.
func (d *Dispatcher) drain(ctx context.Context) {
	for {
		delivery, token, ok := d.claim(ctx)
		if !ok {
			return
		}
		d.deliver(ctx, delivery, token)
	}
}

func (d *Dispatcher) claim(ctx context.Context) (storage.NotificationDelivery, string, bool) {
	if !d.gate.Open() {
		return storage.NotificationDelivery{}, "", false
	}
	now := d.cfg.Clock.Now().UTC()
	token := ids.New("ntl")
	delivery, err := d.cfg.Store.ClaimNotificationDelivery(ctx, token, now, now.Add(leaseDuration))
	if errors.Is(err, storage.ErrNotFound) {
		return storage.NotificationDelivery{}, "", false
	}
	if err != nil {
		if ctx.Err() == nil {
			d.cfg.Logger.Warn("notify: claim delivery", "err", err)
		}
		return storage.NotificationDelivery{}, "", false
	}
	return delivery, token, true
}

func (d *Dispatcher) deliver(ctx context.Context, delivery storage.NotificationDelivery, token string) {
	if !d.Configured() {
		d.settle(ctx, delivery, token, skipped("email is not configured on this deployment"))
		return
	}
	// A dispatcher that crashes mid-send leaves its lease to expire, and the
	// next claim counts another attempt. This stops that loop.
	if delivery.Attempts > maxAttempts {
		d.settle(ctx, delivery, token, storage.NotificationOutcome{Status: storage.NotificationFailed, Detail: "gave up after repeated attempts"})
		return
	}
	// A closed request needs no email; skip it before asking the identity
	// provider anything.
	if (delivery.Kind == storage.NotificationApproval || delivery.Kind == storage.NotificationDecisionOutside) &&
		delivery.ApprovalStatus != "pending" {
		d.settle(ctx, delivery, token, skipped("approval is no longer pending"))
		return
	}

	var address string
	if delivery.Kind == storage.NotificationDecisionOutside {
		// Someone outside the workspace: the delivery names their address,
		// and there is no membership to check.
		address = strings.TrimPrefix(delivery.UserID, "email:")
	} else {
		// Task details must not reach someone who has left the workspace. An
		// unreachable provider retries rather than sending unchecked.
		member, err := d.cfg.Members.IsMember(ctx, delivery.OrgID, delivery.UserID)
		if err != nil {
			d.settle(ctx, delivery, token, d.retry(delivery, fmt.Errorf("check membership: %w", err)))
			return
		}
		if !member {
			d.settle(ctx, delivery, token, skipped("no longer a member of the workspace"))
			return
		}
		address, err = d.cfg.Emails.Email(ctx, delivery.UserID)
		if errors.Is(err, ErrNoEmail) {
			d.settle(ctx, delivery, token, skipped("no verified email address"))
			return
		}
		if err != nil {
			d.settle(ctx, delivery, token, d.retry(delivery, fmt.Errorf("look up email: %w", err)))
			return
		}
	}

	// Rendered once the address is known: a question's link and reply
	// address are issued for it.
	message, skip, err := d.render(ctx, delivery, address)
	if err != nil {
		d.settle(ctx, delivery, token, d.retry(delivery, err))
		return
	}
	if skip != "" {
		d.settle(ctx, delivery, token, skipped(skip))
		return
	}
	message.To = address
	message.IdempotencyKey = "notify:" + delivery.EventID + ":" + delivery.UserID
	if delivery.Attention != nil {
		message.IdempotencyKey = "notify:attention:" + delivery.Attention.ItemID + ":" + delivery.UserID
	}
	if err := d.cfg.Sender.Send(ctx, message); err != nil {
		var sendErr *SendError
		if errors.As(err, &sendErr) && sendErr.Permanent() {
			d.settle(ctx, delivery, token, storage.NotificationOutcome{Status: storage.NotificationFailed, Detail: err.Error()})
			return
		}
		d.settle(ctx, delivery, token, d.retry(delivery, err))
		return
	}
	d.settle(ctx, delivery, token, storage.NotificationOutcome{Status: storage.NotificationSent})
}

// render builds the email for a delivery. A non-empty skip reason means the
// email is no longer worth sending.
func (d *Dispatcher) render(ctx context.Context, delivery storage.NotificationDelivery, address string) (Message, string, error) {
	switch delivery.Kind {
	case storage.NotificationApproval:
		// Someone already answered, or it expired: the email would only send
		// people to a closed request.
		if delivery.ApprovalStatus != "pending" {
			return Message{}, "approval is no longer pending", nil
		}
		var data struct {
			Approval struct {
				ID           string          `json:"id"`
				Kind         string          `json:"kind"`
				Question     string          `json:"question"`
				MandateTitle *string         `json:"mandate_title"`
				Prompt       *shadway.Ask    `json:"prompt"`
				ExpiresAt    *time.Time      `json:"expires_at"`
				Route        json.RawMessage `json:"route"`
				Action       struct {
					Capability  string `json:"capability"`
					Consequence string `json:"consequence"`
				} `json:"action"`
			} `json:"approval"`
		}
		if err := json.Unmarshal(delivery.EventData, &data); err != nil {
			return Message{}, "", fmt.Errorf("decode approval event: %w", err)
		}
		if data.Approval.Kind == storage.ApprovalKindDecision && data.Approval.Prompt != nil && d.cfg.Links != nil {
			token, replyTo, err := d.cfg.Links.IssueLink(ctx, data.Approval.ID, delivery.OrgID, delivery.UserID, address)
			if err != nil {
				return Message{}, "", fmt.Errorf("issue answer link: %w", err)
			}
			q := data.Approval.Prompt
			content := DecisionContent{
				Workspace: delivery.OrgName, MandateID: delivery.MandateID, Headline: q.Headline, Why: q.Why,
				OtherAllowed: !q.NoOther, Next: q.Next, Token: token, Replies: replyTo != "",
				Owner: len(data.Approval.Route) == 0 || string(data.Approval.Route) == "null",
			}
			if data.Approval.MandateTitle != nil {
				content.JobTitle = *data.Approval.MandateTitle
			}
			for _, c := range q.Choices {
				content.Choices = append(content.Choices, DecisionChoice{
					ID: c.ID, Label: c.Label, Detail: c.Detail, Suggested: c.Suggested, Warning: c.Warning,
				})
			}
			m := RenderDecision(d.cfg.AppBaseURL, content)
			m.ReplyTo = replyTo
			return m, "", nil
		}
		return RenderApproval(d.cfg.AppBaseURL, ApprovalContent{
			Workspace: delivery.OrgName, ApprovalID: data.Approval.ID, Question: data.Approval.Question,
			Capability: data.Approval.Action.Capability, Consequence: data.Approval.Action.Consequence,
			ExpiresAt: data.Approval.ExpiresAt,
		}), "", nil
	case storage.NotificationDecisionOutside:
		return d.renderOutside(ctx, delivery, address)
	case storage.NotificationTaskFinished, storage.NotificationTaskFailed:
		var data struct {
			Mandate struct {
				CurrentState struct {
					Summary string `json:"summary"`
				} `json:"current_state"`
			} `json:"mandate"`
		}
		if err := json.Unmarshal(delivery.EventData, &data); err != nil {
			return Message{}, "", fmt.Errorf("decode status event: %w", err)
		}
		return RenderTask(d.cfg.AppBaseURL, TaskContent{
			Workspace: delivery.OrgName, MandateID: delivery.MandateID, Objective: delivery.Objective,
			Summary: data.Mandate.CurrentState.Summary,
		}, delivery.Kind == storage.NotificationTaskFailed), "", nil
	case storage.NotificationInboundMessage:
		a := delivery.Attention
		if a == nil {
			return Message{}, "", errors.New("inbound message notification has no attention item")
		}
		// Someone already dealt with it: the email would point at nothing.
		if a.Status != "open" {
			return Message{}, "attention item is no longer open", nil
		}
		return RenderInboundMessage(d.cfg.AppBaseURL, InboundMessageContent{
			Workspace: delivery.OrgName, ContactAddress: a.ContactAddress,
			WorkspaceAddress: a.WorkspaceAddress, MessageCount: a.MessageCount,
		}), "", nil
	}
	return Message{}, "", fmt.Errorf("unknown notification kind %q", delivery.Kind)
}

// retry schedules another attempt with exponential backoff, or gives up once
// the delivery has used its attempts.
func (d *Dispatcher) retry(delivery storage.NotificationDelivery, cause error) storage.NotificationOutcome {
	if delivery.Attempts >= maxAttempts {
		return storage.NotificationOutcome{Status: storage.NotificationFailed, Detail: truncate(cause.Error())}
	}
	delay := baseBackoff << min(delivery.Attempts-1, 10)
	if delay > maxBackoff {
		delay = maxBackoff
	}
	next := d.cfg.Clock.Now().UTC().Add(delay)
	return storage.NotificationOutcome{Status: storage.NotificationPending, Detail: truncate(cause.Error()), NextAttemptAt: &next}
}

func (d *Dispatcher) settle(ctx context.Context, delivery storage.NotificationDelivery, token string, outcome storage.NotificationOutcome) {
	outcome.Detail = truncate(outcome.Detail)
	err := d.cfg.Store.SettleNotificationDelivery(ctx, delivery.ID, token, outcome, d.cfg.Clock.Now().UTC())
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		d.cfg.Logger.Warn("notify: settle delivery", "delivery", delivery.ID, "status", outcome.Status, "err", err)
	}
}

func skipped(reason string) storage.NotificationOutcome {
	return storage.NotificationOutcome{Status: storage.NotificationSkipped, Detail: reason}
}

func truncate(detail string) string {
	if len(detail) > 500 {
		return detail[:500]
	}
	return detail
}

// renderOutside renders a job's question to someone outside the workspace.
func (d *Dispatcher) renderOutside(ctx context.Context, delivery storage.NotificationDelivery, address string) (Message, string, error) {
	if d.cfg.Links == nil {
		return Message{}, "answer links are not configured", nil
	}
	var data struct {
		Approval struct {
			ID     string       `json:"id"`
			Prompt *shadway.Ask `json:"prompt"`
		} `json:"approval"`
	}
	if err := json.Unmarshal(delivery.EventData, &data); err != nil {
		return Message{}, "", fmt.Errorf("decode approval event: %w", err)
	}
	q := data.Approval.Prompt
	if q == nil || q.To == nil {
		return Message{}, "the question has no outside recipient", nil
	}
	token, replyTo, err := d.cfg.Links.IssueLink(ctx, data.Approval.ID, delivery.OrgID, "", address)
	if err != nil {
		return Message{}, "", fmt.Errorf("issue answer link: %w", err)
	}
	starter := ""
	if d.cfg.Names != nil && delivery.StarterUser != "" {
		name, err := d.cfg.Names(ctx, delivery.StarterUser)
		if err != nil {
			return Message{}, "", fmt.Errorf("look up the starter's name: %w", err)
		}
		starter = name
	}
	content := OutsideContent{
		Workspace: delivery.OrgName, Starter: starter, RecipientName: q.To.Name,
		Headline: q.Headline, Why: q.Why, Facts: q.Facts, OtherAllowed: !q.NoOther,
		Token: token, Replies: replyTo != "", DueAt: q.DueAt,
	}
	for _, c := range q.Choices {
		content.Choices = append(content.Choices, DecisionChoice{ID: c.ID, Label: c.Label, Detail: c.Detail, Suggested: c.Suggested, Warning: c.Warning})
	}
	m := RenderOutside(d.cfg.AppBaseURL, content)
	m.ReplyTo = replyTo
	m.FromName = outsideFromName(starter, delivery.OrgName)
	return m, "", nil
}

// outsideFromName is the sender an outside person sees: the person the job
// works for, via Shadway, so it is clear who is asking and that it is
// Shadway sending.
func outsideFromName(starter, workspace string) string {
	switch {
	case starter != "":
		return starter + " via Shadway"
	case workspace != "":
		return workspace + " via Shadway"
	}
	return "Shadway"
}

// UseGate stops the dispatcher claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (d *Dispatcher) UseGate(g *workgate.Gate) { d.gate = g }
