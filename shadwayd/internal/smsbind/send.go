package smsbind

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type sendStore interface {
	OwnsSMSMessage(context.Context, string, string, string) (bool, error)
	LoadMandateForTask(context.Context, string) (storage.TaskMandate, error)
	ClaimSMSSend(context.Context, string, string, string, []byte) (json.RawMessage, bool, error)
	ObserveSMSSend(context.Context, string, string, string, json.RawMessage) error
	CompleteSMSSend(context.Context, string, string, string, json.RawMessage) error
}

// conversationStore threads sends into conversations. It is separate from
// sendStore because a send is still correct without it: the message goes out,
// only the reply routing and the thread view are missing.
type conversationStore interface {
	OpenOutboundConversation(context.Context, storage.OutboundOpen) (storage.Conversation, error)
	RecordOutboundMessage(context.Context, storage.OutboundMessage) error
	SetConversationConsent(ctx context.Context, id, consent string, at time.Time) error
}

type durableSender struct {
	guard         *recipients.DispatchGuard
	channel       shadway.Channel
	store         sendStore
	conversations conversationStore
	lookup        func(context.Context, string) (sms.Message, error)
	now           func() time.Time
	log           *slog.Logger
}

var _ shadway.Channel = (*durableSender)(nil)

func (s *durableSender) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	if ex.Action.Name != sms.ActionSend && ex.Action.Name != sms.ActionGetMessage {
		return shadway.Result{}, errors.New("smsbind: unsupported SMS action")
	}
	if ex.IdempotencyKey == "" {
		return shadway.Result{}, errors.New("smsbind: missing idempotency key")
	}
	taskID, err := sendTaskID(ex.IdempotencyKey)
	if err != nil {
		return shadway.Result{}, err
	}
	scope, err := s.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return shadway.Result{}, err
	}
	if ex.Action.Name == sms.ActionGetMessage {
		messageID, _ := ex.Action.Params["message_id"].(string)
		owned, err := s.store.OwnsSMSMessage(ctx, scope.OrgID, scope.Mode, messageID)
		if err != nil {
			return shadway.Result{}, err
		}
		if !owned {
			return shadway.Result{Err: "sms_message_not_found"}, nil
		}
		return s.channel.Execute(ctx, ex)
	}
	// A deployment-wide messaging profile can choose a sender belonging to a
	// different tenant. Require a sender pinned by this resource until the
	// shared-number allocator supplies a tenant-bound routing credential.
	if ex.Credentials.Ref == "" {
		return shadway.Result{Err: "sms_sender_unavailable"}, nil
	}
	// Include the resolved routing identity; never persist credentials or body.
	payload, err := json.Marshal(struct {
		Action shadway.Action `json:"action"`
		Ref    string         `json:"ref"`
	}{Action: ex.Action, Ref: ex.Credentials.Ref})
	if err != nil {
		return shadway.Result{}, err
	}
	hash := sha256.Sum256(payload)
	previous, claimed, err := s.store.ClaimSMSSend(ctx, ex.IdempotencyKey, scope.OrgID, scope.Mode, hash[:])
	if err != nil {
		return shadway.Result{}, err
	}
	uncertain := shadway.Result{OK: false, Err: "sms_send_uncertain", Indeterminate: true}
	if !claimed {
		if len(previous) == 0 {
			return uncertain, nil
		}
		var result shadway.Result
		if err := json.Unmarshal(previous, &result); err != nil {
			return uncertain, nil
		}
		if result.Indeterminate {
			return s.reconcileObservedSend(ctx, ex, scope, result)
		}
		return result, nil
	}
	if s.guard != nil {
		destination, _ := ex.Action.Params["to"].(string)
		allowed, err := s.guard.Phone(ctx, scope.OrgID, destination)
		if err != nil {
			// The provider has not been called. Resolve the claimed intent as a
			// retryable user-visible refusal so replay cannot strand the action in
			// an ambiguous sent state. A new operation may retry verification.
			return s.completeBeforeDispatch(ctx, ex.IdempotencyKey, scope, "recipient_verification_unavailable")
		}
		if !allowed {
			return s.completeBeforeDispatch(ctx, ex.IdempotencyKey, scope, "recipient_not_permitted")
		}
	}
	conv, refusal, err := s.openConversation(ctx, ex, scope)
	if err != nil {
		return s.completeBeforeDispatch(ctx, ex.IdempotencyKey, scope, "sms_conversation_unavailable")
	}
	if refusal != "" {
		return s.completeBeforeDispatch(ctx, ex.IdempotencyKey, scope, refusal)
	}
	result, err := s.channel.Execute(ctx, ex)
	if err != nil {
		return uncertain, nil
	}
	result = s.thread(ctx, ex, scope, conv, result)
	if result.Indeterminate {
		messageID, ok := result.Output["message_id"].(string)
		if !ok || messageID == "" || result.Proof != "sms://message/"+messageID {
			return uncertain, nil
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return uncertain, err
		}
		if err := s.store.ObserveSMSSend(ctx, ex.IdempotencyKey, scope.OrgID, scope.Mode, encoded); err != nil {
			return uncertain, err
		}
		return result, nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return uncertain, nil
	}
	if err := s.store.CompleteSMSSend(ctx, ex.IdempotencyKey, scope.OrgID, scope.Mode, encoded); err != nil {
		return uncertain, nil
	}
	return result, nil
}

// completeBeforeDispatch records a definitive no-send outcome. If persistence
// fails the caller receives uncertainty, but replay still cannot send again.
func (s *durableSender) completeBeforeDispatch(ctx context.Context, key string, scope storage.TaskMandate, code string) (shadway.Result, error) {
	result := shadway.Result{Err: code}
	encoded, err := json.Marshal(result)
	if err != nil {
		return shadway.Result{Err: "sms_send_uncertain", Indeterminate: true}, err
	}
	if err := s.store.CompleteSMSSend(ctx, key, scope.OrgID, scope.Mode, encoded); err != nil {
		return shadway.Result{Err: "sms_send_uncertain", Indeterminate: true}, err
	}
	return result, nil
}

// reconcileObservedSend only reads an already-accepted provider message. A
// mismatch or unavailable receipt retains the original uncertain observation;
// no path through this method can issue another send.
func (s *durableSender) reconcileObservedSend(ctx context.Context, ex shadway.Execution, scope storage.TaskMandate, observed shadway.Result) (shadway.Result, error) {
	if s.lookup == nil {
		return observed, nil
	}
	messageID, ok := observed.Output["message_id"].(string)
	if !ok || messageID == "" || observed.Proof != "sms://message/"+messageID {
		return observed, nil
	}
	destination, ok := ex.Action.Params["to"].(string)
	if !ok || destination == "" || ex.Credentials.Ref == "" {
		return observed, nil
	}
	message, err := s.lookup(ctx, messageID)
	if err != nil || message.ID != messageID || message.From != ex.Credentials.Ref || message.To != destination {
		return observed, nil
	}
	result := sms.SendResult(message)
	if result.Indeterminate || !result.OK {
		return observed, nil
	}
	// Opening is idempotent, so the reconciled receipt joins the same thread
	// the original dispatch opened.
	if conv, refusal, err := s.openConversation(ctx, ex, scope); err == nil && refusal == "" {
		result = s.thread(ctx, ex, scope, conv, result)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return observed, err
	}
	if err := s.store.CompleteSMSSend(ctx, ex.IdempotencyKey, scope.OrgID, scope.Mode, encoded); err != nil {
		return observed, err
	}
	return result, nil
}

// openConversation returns the thread a send is about to use and links the
// job to it. A zero conversation with no refusal means threading is off. The
// refusal names a definitive no-send: the recipient opted out, or the sending
// number no longer belongs to the tenant.
func (s *durableSender) openConversation(ctx context.Context, ex shadway.Execution, scope storage.TaskMandate) (storage.Conversation, string, error) {
	if s.conversations == nil {
		return storage.Conversation{}, "", nil
	}
	to, _ := ex.Action.Params["to"].(string)
	destination, err := recipients.CanonicalDestination("phone", to)
	if err != nil {
		// Not a US number, so no thread can be keyed on it. The vendor
		// decides whether the send itself is deliverable.
		return storage.Conversation{}, "", nil
	}
	conv, err := s.conversations.OpenOutboundConversation(ctx, storage.OutboundOpen{
		OrgID: scope.OrgID, Mode: scope.Mode, MandateID: scope.MandateID,
		WorkspaceAddress: ex.Credentials.Ref, ContactAddress: destination, At: s.clock(),
	})
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Conversation{}, "sms_sender_unavailable", nil
	}
	if err != nil {
		return storage.Conversation{}, "", err
	}
	if conv.Consent == storage.ConsentOptedOut {
		return storage.Conversation{}, "sms_recipient_opted_out", nil
	}
	return conv, "", nil
}

// thread attaches a settled send to its conversation: the conversation id
// goes into the receipt, which opens the job's reply wait, and the message is
// appended to the thread. Recording the message is best effort, because the
// text already went out and the receipt must say so.
func (s *durableSender) thread(ctx context.Context, ex shadway.Execution, scope storage.TaskMandate, conv storage.Conversation, result shadway.Result) shadway.Result {
	if conv.ID == "" {
		return result
	}
	if result.Err == "sms_recipient_opted_out" {
		if err := s.conversations.SetConversationConsent(ctx, conv.ID, storage.ConsentOptedOut, s.clock()); err != nil {
			s.logger().Warn("sms: record opt-out", "conversation", conv.ID, "err", err)
		}
		return result
	}
	if !result.OK {
		return result
	}
	messageID, _ := result.Output["message_id"].(string)
	body, _ := ex.Action.Params["body"].(string)
	segments, _ := result.Output["segments"].(int64)
	status, _ := result.Output["status"].(string)
	if err := s.conversations.RecordOutboundMessage(ctx, storage.OutboundMessage{
		Conversation: conv, MandateID: scope.MandateID, ProviderMessageID: messageID,
		Body: body, Parts: segments, Status: status, OccurredAt: s.clock(),
	}); err != nil {
		s.logger().Warn("sms: record outbound message", "conversation", conv.ID, "err", err)
	}
	output := make(map[string]any, len(result.Output)+1)
	for k, v := range result.Output {
		output[k] = v
	}
	output["conversation_id"] = conv.ID
	labels := make(map[string]shadway.SecurityLabel, len(result.OutputLabels)+1)
	for k, v := range result.OutputLabels {
		labels[k] = v
	}
	labels["conversation_id"] = shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
	result.Output, result.OutputLabels = output, labels
	return result
}

func (s *durableSender) clock() time.Time {
	if s.now == nil {
		return time.Now().UTC()
	}
	return s.now()
}

func (s *durableSender) logger() *slog.Logger {
	if s.log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.log
}

// sendTaskID follows the runtime execution key format, including nested
// invocation coordinates. The key is supplied by the runtime, never the model.
func sendTaskID(key string) (string, error) {
	rest, ok := strings.CutPrefix(key, "exec:")
	if !ok {
		return "", errors.New("smsbind: invalid execution key")
	}
	if i := strings.LastIndex(rest, ":inv:"); i > 0 {
		return rest[:i], nil
	}
	i := strings.LastIndexByte(rest, ':')
	if i <= 0 {
		return "", errors.New("smsbind: missing execution coordinates")
	}
	wake := strings.LastIndexByte(rest[:i], ':')
	if wake <= 0 {
		return "", errors.New("smsbind: missing wake coordinate")
	}
	return rest[:wake], nil
}
