package runtimeadapt

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/approvalview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	maxApprovalActionBytes = 256 * 1024
	maxApprovalRouteBytes  = 512
	maxApprovalLifetime    = 7 * 24 * time.Hour
	maxApprovalAudience    = 50
)

// ApprovalNotifier is the hosted Notifier boundary. A runtime request becomes
// an approval row, a needs_approval mandate projection, and its public event in
// one database transaction. It does not contact an external messaging provider;
// API clients, SSE, and webhooks observe the durable request independently.
type ApprovalNotifier struct {
	store *storage.Store
}

var _ shadway.Notifier = (*ApprovalNotifier)(nil)
var _ agent.ApprovalObserver = (*ApprovalNotifier)(nil)
var _ agent.ApprovalRouteObserver = (*ApprovalNotifier)(nil)

// NewApprovalNotifier binds approval notifications to durable storage.
func NewApprovalNotifier(store *storage.Store) *ApprovalNotifier {
	return &ApprovalNotifier{store: store}
}

// Notify validates the runtime-owned envelope and persists it idempotently.
// Tenant scope is resolved from TaskID inside storage; no caller-supplied
// organization or mode is trusted.
func (n *ApprovalNotifier) Notify(ctx context.Context, notification shadway.Notification) error {
	parsed, err := parseApprovalNotification(notification)
	if err != nil {
		return err
	}

	approvalID := ids.New("apr")
	metadata, err := json.Marshal(parsed.metadata)
	if err != nil {
		return fmt.Errorf("runtimeadapt: marshal approval metadata: %w", err)
	}
	_, _, err = n.store.CreateApproval(ctx, storage.NewApproval{
		ID:              approvalID,
		TaskID:          parsed.taskID,
		Question:        parsed.question,
		Action:          parsed.action,
		ActionDigest:    parsed.actionDigest,
		WorkflowID:      parsed.workflowID,
		ResumeTopic:     parsed.resumeTopic,
		RequestedAt:     parsed.requestedAt,
		ExpiresAt:       parsed.expiresAt,
		Metadata:        metadata,
		NotificationKey: notification.IdempotencyKey,
		EventFor:        approvalRequestedEvent,
		Route:           parsed.route,
		Audience:        parsed.audience,
	})
	if errors.Is(err, storage.ErrMandateTerminal) {
		// A terminal mandate won the race. There is no useful human decision to
		// request and retrying the durable step cannot change that fact.
		return nil
	}
	if err != nil {
		return fmt.Errorf("runtimeadapt: persist approval notification: %w", err)
	}
	return nil
}

// ExpireApproval closes the durable request after the matching DBOS receive
// reaches its deadline. The storage operation is idempotent under step replay.
func (n *ApprovalNotifier) ExpireApproval(
	ctx context.Context,
	notificationKey string,
	at time.Time,
) error {
	return n.store.ExpireApproval(ctx, notificationKey, at, approvalResolvedRuntimeEvent)
}

// ExtendApproval moves a "keep waiting" request's deadline forward.
func (n *ApprovalNotifier) ExtendApproval(ctx context.Context, notificationKey string, until time.Time) (string, error) {
	return n.store.ExtendApproval(ctx, notificationKey, until)
}

// SkipApproval closes a request nobody answered under a skip or fallback
// route, unless a person's answer got there first.
func (n *ApprovalNotifier) SkipApproval(ctx context.Context, notificationKey string, at time.Time) (string, error) {
	return n.store.SkipApproval(ctx, notificationKey, at, approvalResolvedRuntimeEvent)
}

func approvalRequestedEvent(approval storage.Approval) (outbox.Event, error) {
	view, err := approvalview.Project(approval)
	if err != nil {
		return outbox.Event{}, err
	}
	payload, err := json.Marshal(gen.ApprovalEventData{Approval: view})
	if err != nil {
		return outbox.Event{}, fmt.Errorf("runtimeadapt: marshal approval notification: %w", err)
	}
	return outbox.Event{
		Type:       outbox.TypeMandateApprovalRequested,
		Data:       payload,
		OccurredAt: approval.RequestedAt,
	}, nil
}

func approvalResolvedRuntimeEvent(approval storage.Approval) (outbox.Event, error) {
	view, err := approvalview.Project(approval)
	if err != nil {
		return outbox.Event{}, err
	}
	payload, err := json.Marshal(gen.ApprovalEventData{Approval: view})
	if err != nil {
		return outbox.Event{}, fmt.Errorf("runtimeadapt: marshal approval resolution: %w", err)
	}
	return outbox.Event{
		Type: outbox.TypeApprovalResolved, Data: payload, OccurredAt: approval.UpdatedAt,
	}, nil
}

type approvalNotification struct {
	taskID       string
	workflowID   string
	resumeTopic  string
	question     string
	action       json.RawMessage
	actionDigest string
	requestedAt  time.Time
	expiresAt    time.Time
	metadata     map[string]string
	route        *shadway.ApprovalRoute
	audience     []string
}

func parseApprovalNotification(notification shadway.Notification) (approvalNotification, error) {
	if notification.IdempotencyKey == "" {
		return approvalNotification{}, errors.New("runtimeadapt: approval notification key is required")
	}
	if len(notification.IdempotencyKey) > maxApprovalRouteBytes {
		return approvalNotification{}, errors.New("runtimeadapt: approval notification key is too long")
	}
	question := strings.TrimSpace(notification.Body)
	if question == "" || utf8.RuneCountInString(question) > 2000 {
		return approvalNotification{}, errors.New("runtimeadapt: approval question must contain 1 to 2000 characters")
	}
	taskID := notification.Meta["task_id"]
	workflowID := notification.Meta["workflow_id"]
	resumeTopic := notification.Meta["resume_topic"]
	if taskID == "" || workflowID == "" || resumeTopic == "" {
		return approvalNotification{}, errors.New("runtimeadapt: approval routing metadata is incomplete")
	}
	if len(taskID) > maxApprovalRouteBytes || len(workflowID) > maxApprovalRouteBytes ||
		len(resumeTopic) > maxApprovalRouteBytes {
		return approvalNotification{}, errors.New("runtimeadapt: approval routing metadata is too long")
	}
	if workflowID != taskID {
		return approvalNotification{}, errors.New("runtimeadapt: approval workflow must match its task")
	}

	var action gen.ProposedAction
	actionJSON := []byte(notification.Meta["action"])
	if len(actionJSON) == 0 || len(actionJSON) > maxApprovalActionBytes {
		return approvalNotification{}, errors.New("runtimeadapt: approval action has an invalid size")
	}
	if err := json.Unmarshal(actionJSON, &action); err != nil {
		return approvalNotification{}, fmt.Errorf("runtimeadapt: decode approval action: %w", err)
	}
	if action.Capability == "" || action.Arguments == nil {
		return approvalNotification{}, errors.New("runtimeadapt: approval action is incomplete")
	}
	actionDigest := notification.Meta["action_digest"]
	digestBytes, err := hex.DecodeString(actionDigest)
	if err != nil || len(digestBytes) != 32 {
		return approvalNotification{}, errors.New("runtimeadapt: approval action digest is invalid")
	}

	requestedAt, err := time.Parse(time.RFC3339Nano, notification.Meta["requested_at"])
	if err != nil {
		return approvalNotification{}, fmt.Errorf("runtimeadapt: decode approval requested_at: %w", err)
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, notification.Meta["expires_at"])
	if err != nil {
		return approvalNotification{}, fmt.Errorf("runtimeadapt: decode approval expires_at: %w", err)
	}
	if !expiresAt.After(requestedAt) {
		return approvalNotification{}, errors.New("runtimeadapt: approval expiry must follow its request time")
	}
	if expiresAt.Sub(requestedAt) > maxApprovalLifetime {
		return approvalNotification{}, errors.New("runtimeadapt: approval lifetime exceeds seven days")
	}

	var route *shadway.ApprovalRoute
	if raw := notification.Meta["route"]; raw != "" {
		route = new(shadway.ApprovalRoute)
		if err := json.Unmarshal([]byte(raw), route); err != nil {
			return approvalNotification{}, fmt.Errorf("runtimeadapt: decode approval route: %w", err)
		}
		if err := (shadway.ApprovalRouting{Routes: []shadway.ApprovalRoute{*route}}).Validate(); err != nil {
			return approvalNotification{}, fmt.Errorf("runtimeadapt: approval route is invalid: %w", err)
		}
	}
	var audience []string
	if raw := notification.Meta["audience"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &audience); err != nil {
			return approvalNotification{}, fmt.Errorf("runtimeadapt: decode approval audience: %w", err)
		}
		if len(audience) > maxApprovalAudience {
			audience = audience[:maxApprovalAudience]
		}
	}

	metadata := map[string]string{}
	for _, key := range []string{"kind", "input_fields", "field_name", "field_label", "field_kind", "reason", "protected_disclosures"} {
		if value := notification.Meta[key]; value != "" {
			metadata[key] = value
		}
	}
	return approvalNotification{
		taskID:       taskID,
		workflowID:   workflowID,
		resumeTopic:  resumeTopic,
		question:     question,
		action:       actionJSON,
		actionDigest: actionDigest,
		requestedAt:  requestedAt.UTC(),
		expiresAt:    expiresAt.UTC(),
		metadata:     metadata,
		route:        route,
		audience:     audience,
	}, nil
}
