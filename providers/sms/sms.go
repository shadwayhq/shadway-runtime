// Package sms adapts a messaging backend to Shadway's sms capability. The
// provider is vendor-neutral: the concrete backend (Telnyx today) satisfies
// [Client], and the composition root injects it, so the vendor never leaks into
// the action vocabulary or the rest of the system.
package sms

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
)

const (
	ActionSend       = "sms.send"
	ActionGetMessage = "sms.get_message"
	// ActionReply answers a conversation. It takes no recipient: the
	// conversation fixes who receives it, so a job started by one person's
	// text can only ever answer that person.
	ActionReply            = "sms.reply"
	ActionReadConversation = "sms.read_conversation"
	// ActionAttachToJob and ActionOpenJob hand a conversation to other work.
	// They run only inside an intake job, which may pass a text on but never
	// act on it.
	ActionAttachToJob = "sms.attach_to_job"
	ActionOpenJob     = "sms.open_job"
	// ActionEscalate hands a conversation to a person when no job should take
	// it, such as a sensitive request from an unverified sender.
	ActionEscalate = "sms.escalate"
	maxSMSParts    = 100
)

var Actions = shadway.MustVocabulary(
	shadway.ActionSpec{Name: ActionSend, Description: "Send one SMS message.", Effect: shadway.EffectWrite,
		Repeat: &shadway.RepeatPolicy{IdentityFields: []string{"to"}},
		Params: []shadway.ParamSpec{
			{Key: "to", Type: shadway.ParamString, Role: shadway.RoleRecipient, Required: true, MaxLen: 64},
			{Key: "body", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: 1600},
		}, Output: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Required: true},
			{Key: "status", Type: shadway.ParamString, Required: true},
			{Key: "segments", Type: shadway.ParamInteger},
			{Key: "conversation_id", Type: shadway.ParamString},
		}},
	shadway.ActionSpec{Name: ActionGetMessage, Description: "Read delivery status for an SMS.", Effect: shadway.EffectRead, Idempotent: true,
		Params: []shadway.ParamSpec{{Key: "message_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: 256}},
		Output: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Required: true},
			{Key: "status", Type: shadway.ParamString, Required: true},
		}},
)

// ConversationActions answer and hand off SMS conversations. They are not
// part of the vendor provider's vocabulary: executing them needs the
// application's conversation state (who the thread is with, which jobs it is
// linked to), so the application's channel serves them alongside Actions.
var ConversationActions = shadway.MustVocabulary(
	shadway.ActionSpec{Name: ActionReply, Description: "Reply in an SMS conversation, from the number the contact texted.", Effect: shadway.EffectWrite,
		Params: []shadway.ParamSpec{
			{Key: "conversation_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: 64},
			{Key: "body", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: 1600},
			{Key: "commits", Type: shadway.ParamBoolean, Role: shadway.RoleNone, Description: "True if the reply accepts, confirms, or agrees to anything on the org's behalf."},
		}, Output: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Required: true},
			{Key: "status", Type: shadway.ParamString, Required: true},
			{Key: "segments", Type: shadway.ParamInteger},
			{Key: "conversation_id", Type: shadway.ParamString},
		}},
	shadway.ActionSpec{Name: ActionReadConversation, Description: "Read the recent messages in an SMS conversation and whether the contact is verified.", Effect: shadway.EffectRead, Idempotent: true,
		Params: []shadway.ParamSpec{
			{Key: "conversation_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: 64},
			{Key: "limit", Type: shadway.ParamInteger, Role: shadway.RoleNone, Min: floatPtr(1), Max: floatPtr(50)},
		}, Output: []shadway.ParamSpec{
			{Key: "contact_address", Type: shadway.ParamString, Required: true},
			{Key: "contact_verified", Type: shadway.ParamBoolean, Required: true},
			{Key: "consent", Type: shadway.ParamString, Required: true},
			{Key: "messages", Type: shadway.ParamObjectList, Required: true, MaxLen: 50},
		}},
	shadway.ActionSpec{Name: ActionAttachToJob, Description: "Hand this conversation to a running job that is already working with this contact.", Effect: shadway.EffectWrite,
		Params: []shadway.ParamSpec{
			{Key: "conversation_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: 64},
			{Key: "job_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: 64},
			{Key: "note", Type: shadway.ParamString, Role: shadway.RoleFreeText, MaxLen: 2000, Description: "What the job should know about the contact's request."},
		}, Output: []shadway.ParamSpec{
			{Key: "job_id", Type: shadway.ParamString, Required: true},
		}},
	shadway.ActionSpec{Name: ActionEscalate, Description: "Ask a person on the team to handle this conversation.", Effect: shadway.EffectWrite,
		Params: []shadway.ParamSpec{
			{Key: "conversation_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: 64},
			{Key: "reason", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: 500, Description: "Why a person is needed, in one sentence."},
		}, Output: []shadway.ParamSpec{
			{Key: "attention_item_id", Type: shadway.ParamString, Required: true},
		}},
	shadway.ActionSpec{Name: ActionOpenJob, Description: "Open a new job to act on the contact's request. The job, not this one, may commit to anything.", Effect: shadway.EffectWrite,
		Params: []shadway.ParamSpec{
			{Key: "conversation_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: 64},
			{Key: "objective", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: 2000, Description: "What the new job should get done, in the org's words, not the contact's."},
		}, Output: []shadway.ParamSpec{
			{Key: "job_id", Type: shadway.ParamString, Required: true},
		}},
)

// AllActions is Actions plus ConversationActions, the full sms capability an
// application that holds conversation state exposes.
var AllActions = shadway.MustVocabulary(append(Actions.Specs(), ConversationActions.Specs()...)...)

// ErrRecipientOptedOut means the recipient texted STOP to the sending number.
// It is a definitive refusal, not an uncertain send: the vendor blocked the
// message, and nothing was delivered.
var ErrRecipientOptedOut = errors.New("sms: recipient opted out")

type Message struct {
	ID, Status, Type, From, To, EvidenceRef string
	Parts                                   int64
	CostNanoUSD                             *int64
}
type SendRequest struct{ To, Body, IdempotencyKey string }
type Client interface {
	Send(context.Context, shadway.Credentials, SendRequest) (Message, error)
	GetMessage(context.Context, shadway.Credentials, string) (Message, error)
}
type Provider struct{ client Client }

var _ shadway.Channel = (*Provider)(nil)

func New(client Client) (*Provider, error) {
	if client == nil {
		return nil, fmt.Errorf("sms: client is required")
	}
	return &Provider{client: client}, nil
}
func (p *Provider) Descriptor() provider.Descriptor {
	return provider.Descriptor{Name: "sms", Capability: "sms", Actions: Actions, Channel: p}
}
func (p *Provider) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	var message Message
	var err error
	switch ex.Action.Name {
	case ActionSend:
		if ex.IdempotencyKey == "" {
			return shadway.Result{}, fmt.Errorf("sms: send requires idempotency key")
		}
		if _, provided := ex.Action.Params["from"]; provided {
			return shadway.Result{Err: "sms_sender_not_permitted"}, nil
		}
		message, err = p.client.Send(ctx, ex.Credentials, SendRequest{To: str(ex.Action.Params["to"]), Body: str(ex.Action.Params["body"]), IdempotencyKey: ex.IdempotencyKey})
	case ActionGetMessage:
		message, err = p.client.GetMessage(ctx, ex.Credentials, str(ex.Action.Params["message_id"]))
	default:
		return shadway.Result{}, fmt.Errorf("sms: unknown action %q", ex.Action.Name)
	}
	if errors.Is(err, ErrRecipientOptedOut) {
		return shadway.Result{Err: "sms_recipient_opted_out"}, nil
	}
	if err != nil {
		return shadway.Result{OK: false, Err: "sms_failed", Indeterminate: ex.Action.Name == ActionSend}, nil
	}
	if ex.Action.Name == ActionSend {
		return SendResult(message), nil
	}
	return shadway.Result{OK: true, Output: map[string]any{"message_id": message.ID, "status": message.Status},
		OutputLabels: map[string]shadway.SecurityLabel{"message_id": trusted(), "status": trusted()}, Proof: message.EvidenceRef}, nil
}

// SendResult translates one provider-accepted SMS receipt. An incomplete or
// non-SMS receipt stays uncertain and must not produce chargeable segments.
func SendResult(message Message) shadway.Result {
	if message.ID == "" || message.EvidenceRef != "sms://message/"+message.ID || message.Type != "SMS" || message.Parts <= 0 || message.Parts > maxSMSParts {
		code := "sms_segments_unknown"
		if message.ID == "" || message.EvidenceRef != "sms://message/"+message.ID || message.Type != "SMS" {
			code = "sms_receipt_unsupported"
		}
		return shadway.Result{Err: code, Indeterminate: true, Proof: message.EvidenceRef,
			Output: map[string]any{"message_id": message.ID, "status": message.Status, "type": message.Type}}
	}
	return shadway.Result{OK: true, Output: map[string]any{"message_id": message.ID, "status": message.Status, "segments": message.Parts},
		OutputLabels: map[string]shadway.SecurityLabel{"message_id": trusted(), "status": trusted(), "segments": trusted()},
		Proof:        message.EvidenceRef, CostNanoUSD: message.CostNanoUSD}
}
func str(v any) string { s, _ := v.(string); return s }

func floatPtr(f float64) *float64 { return &f }
func trusted() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
}
