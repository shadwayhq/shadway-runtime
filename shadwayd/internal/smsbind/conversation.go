package smsbind

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Mandate metadata keys the runtime writes on jobs it opens.
const (
	// MetaRole marks a job's role; RoleIntake is an intake job.
	MetaRole   = "shadway_role"
	RoleIntake = "intake"
	// MetaConversation is the conversation an intake job was opened for.
	MetaConversation = "shadway_conversation_id"
	// MetaOrigin keys a runtime-opened job to what opened it, so a retry
	// finds the job instead of opening another.
	MetaOrigin = "shadway_origin"
)

// maxIntakeRepliesPerHour caps how many texts intake jobs send on one
// conversation in an hour. Two automated numbers texting each other stall
// here instead of spinning.
const maxIntakeRepliesPerHour = 20

// JobControl hands a conversation to other work. The inbound router
// implements it; it is injected after construction because the router is
// built from the same provider graph this binding belongs to.
type JobControl interface {
	OpenJob(ctx context.Context, r OpenJobRequest) (string, error)
	AttachToJob(ctx context.Context, r AttachRequest) error
	// Escalate raises the conversation to a person and returns the
	// attention item that tracks it.
	Escalate(ctx context.Context, r EscalateRequest) (string, error)
}

// EscalateRequest asks a person to take a conversation.
type EscalateRequest struct {
	Conversation storage.Conversation
	Reason       string
}

// OpenJobRequest asks for a new job to act on a contact's request.
type OpenJobRequest struct {
	OrgID, Mode     string
	IntakeMandateID string
	Conversation    storage.Conversation
	SenderVerified  bool
	Objective       string
	// Origin keys the new job so a retried action reuses it.
	Origin string
}

// AttachRequest hands a conversation to a running job.
type AttachRequest struct {
	OrgID, Mode     string
	IntakeMandateID string
	Conversation    storage.Conversation
	JobID           string
	Note            string
	// Origin keys the handoff event so a retried action delivers once.
	Origin string
}

// ErrHandoffDeclined wraps a policy refusal from JobControl (plan capacity,
// a capability the agent lacks). The action reports it as a refusal the
// planner can act on; any other error is an infrastructure failure.
var ErrHandoffDeclined = errors.New("smsbind: handoff declined")

var errNoJobControl = errors.New("smsbind: job control is not configured")

// conversationReader is what the conversation actions read.
type conversationReader interface {
	LoadMandateForTask(context.Context, string) (storage.TaskMandate, error)
	GetMandate(ctx context.Context, id, orgID, mode string) (storage.Mandate, error)
	GetConversation(ctx context.Context, id, orgID, mode string) (storage.Conversation, error)
	ConversationIdentity(ctx context.Context, c storage.Conversation) (storage.ContactIdentity, error)
	ListConversationJobs(ctx context.Context, conversationID string) ([]storage.ConversationJob, error)
	ListConversationMessages(ctx context.Context, conversationID string, limit int32) ([]storage.ConversationMessage, error)
	ListContactOpenJobs(ctx context.Context, contactID, orgID, mode string) ([]storage.ContactJob, error)
	CountIntakeRepliesSince(ctx context.Context, conversationID string, since time.Time) (int, error)
	HasConversationHandoff(ctx context.Context, conversationID, mandateID string, since time.Time) (bool, error)
}

// channel serves the whole sms capability: the vendor actions through the
// durable sender, and the conversation actions over conversation state.
type channel struct {
	sender *durableSender
	store  conversationReader
	jobs   JobControl
	now    func() time.Time
	// judge backs up the reply patterns with the same questions asked of a
	// model (see judged.go). Nil adds nothing.
	judge shadway.Judge
}

var _ shadway.Channel = (*channel)(nil)

// Execute implements shadway.Channel.
func (c *channel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	switch ex.Action.Name {
	case sms.ActionSend, sms.ActionGetMessage:
		return c.sender.Execute(ctx, ex)
	case sms.ActionReply:
		return c.reply(ctx, ex)
	case sms.ActionReadConversation:
		return c.read(ctx, ex)
	case sms.ActionAttachToJob, sms.ActionOpenJob, sms.ActionEscalate:
		return c.handoff(ctx, ex)
	}
	return shadway.Result{}, errors.New("smsbind: unsupported SMS action")
}

// caller is the job executing a conversation action and the conversation it
// names, both resolved from runtime state rather than from the model.
type caller struct {
	scope    storage.TaskMandate
	intake   bool
	started  time.Time
	conv     storage.Conversation
	identity storage.ContactIdentity
}

// resolve loads the calling job and the named conversation, and refuses a
// conversation the job has no part in. An intake job may only touch the
// conversation it was opened for; any other job must already be linked to it,
// by texting the contact or by a handoff.
func (c *channel) resolve(ctx context.Context, ex shadway.Execution) (caller, string, error) {
	if ex.IdempotencyKey == "" {
		return caller{}, "", errors.New("smsbind: missing idempotency key")
	}
	taskID, err := sendTaskID(ex.IdempotencyKey)
	if err != nil {
		return caller{}, "", err
	}
	scope, err := c.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return caller{}, "", err
	}
	mandate, err := c.store.GetMandate(ctx, scope.MandateID, scope.OrgID, scope.Mode)
	if err != nil {
		return caller{}, "", err
	}
	var meta map[string]string
	_ = json.Unmarshal(mandate.Metadata, &meta)
	convID, _ := ex.Action.Params["conversation_id"].(string)
	conv, err := c.store.GetConversation(ctx, convID, scope.OrgID, scope.Mode)
	if errors.Is(err, storage.ErrNotFound) {
		return caller{}, "sms_conversation_not_found", nil
	}
	if err != nil {
		return caller{}, "", err
	}
	out := caller{scope: scope, intake: meta[MetaRole] == RoleIntake, started: mandate.CreatedAt, conv: conv}
	if out.intake {
		if meta[MetaConversation] != conv.ID {
			return caller{}, "sms_conversation_not_permitted", nil
		}
	} else {
		jobs, err := c.store.ListConversationJobs(ctx, conv.ID)
		if err != nil {
			return caller{}, "", err
		}
		if !slices.ContainsFunc(jobs, func(j storage.ConversationJob) bool { return j.MandateID == scope.MandateID }) {
			return caller{}, "sms_conversation_not_permitted", nil
		}
	}
	if out.identity, err = c.store.ConversationIdentity(ctx, conv); err != nil {
		return caller{}, "", err
	}
	return out, "", nil
}

// reply judges a reply against the conversation policy, then sends it as an
// ordinary durable send from the number the contact texted to the contact.
// The recipient and sender come from the conversation, never from the model.
func (c *channel) reply(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	who, refusal, err := c.resolve(ctx, ex)
	if err != nil || refusal != "" {
		return shadway.Result{Err: refusal}, err
	}
	body, _ := ex.Action.Params["body"].(string)
	commits, _ := ex.Action.Params["commits"].(bool)
	check := replyCheck{Body: body, Commits: commits, Intake: who.intake, SenderVerified: who.identity.Verified()}
	if who.intake {
		if check.HandedOff, err = c.store.HasConversationHandoff(ctx, who.conv.ID, who.scope.MandateID, who.started); err != nil {
			return shadway.Result{}, err
		}
		sent, err := c.store.CountIntakeRepliesSince(ctx, who.conv.ID, c.clock().Add(-time.Hour))
		if err != nil {
			return shadway.Result{}, err
		}
		if sent >= maxIntakeRepliesPerHour {
			return shadway.Result{Err: refuseRateLimited}, nil
		}
	}
	if code := judgeReply(check); code != "" {
		return shadway.Result{Err: code}, nil
	}
	identity := admission.Identity{OrgID: who.scope.OrgID, Mode: who.scope.Mode}
	if code := judgeReplyWith(ctx, c.judge, identity, check); code != "" {
		return shadway.Result{Err: code}, nil
	}
	send := ex
	send.Action = shadway.Action{
		Name:     sms.ActionSend,
		Params:   map[string]any{"to": who.conv.ContactAddress, "body": body},
		Audience: []string{who.conv.ContactAddress},
	}
	send.Credentials = shadway.Credentials{Ref: who.conv.WorkspaceAddress}
	return c.sender.Execute(ctx, send)
}

// read returns the conversation's recent messages. Message text is the
// contact's own words, so it is labeled untrusted for the planner.
func (c *channel) read(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	who, refusal, err := c.resolve(ctx, ex)
	if err != nil || refusal != "" {
		return shadway.Result{Err: refusal}, err
	}
	limit := int32(20)
	switch n := ex.Action.Params["limit"].(type) {
	case float64:
		if n >= 1 && n <= 50 {
			limit = int32(n)
		}
	case int64:
		if n >= 1 && n <= 50 {
			limit = int32(n)
		}
	case int:
		if n >= 1 && n <= 50 {
			limit = int32(n)
		}
	}
	messages, err := c.store.ListConversationMessages(ctx, who.conv.ID, limit)
	if err != nil {
		return shadway.Result{}, err
	}
	items := make([]any, 0, len(messages))
	for _, m := range messages {
		body := m.Body
		if m.BodyWithheld {
			body = "[withheld: this message contained a protected value]"
		}
		items = append(items, map[string]any{
			"direction": m.Direction, "body": body, "at": m.OccurredAt.UTC().Format(time.RFC3339),
		})
	}
	trusted := shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
	return shadway.Result{OK: true,
		Output: map[string]any{
			"contact_address": who.conv.ContactAddress, "contact_verified": who.identity.Verified(),
			"consent": who.conv.Consent, "messages": items,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"contact_address": trusted, "contact_verified": trusted, "consent": trusted,
			"messages": {Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPrivate},
		},
	}, nil
}

// handoff passes an intake job's conversation to other work. Only intake
// jobs hand off: any other job already owns its work. A request touching
// payment, identity, or bank details from an unverified sender is not handed
// on at all; it needs the sender verified through the contact on file first.
func (c *channel) handoff(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	who, refusal, err := c.resolve(ctx, ex)
	if err != nil || refusal != "" {
		return shadway.Result{Err: refusal}, err
	}
	if !who.intake {
		return shadway.Result{Err: "sms_intake_only"}, nil
	}
	if c.jobs == nil {
		return shadway.Result{}, errNoJobControl
	}
	label := shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
	trusted := map[string]shadway.SecurityLabel{"job_id": label}
	if ex.Action.Name == sms.ActionEscalate {
		// Escalating is always allowed, whoever the sender is: reaching a
		// person is the safe path for anything intake cannot handle.
		reason, _ := ex.Action.Params["reason"].(string)
		itemID, err := c.jobs.Escalate(ctx, EscalateRequest{Conversation: who.conv, Reason: reason})
		if err != nil {
			return shadway.Result{}, err
		}
		return shadway.Result{OK: true, Output: map[string]any{"attention_item_id": itemID},
			OutputLabels: map[string]shadway.SecurityLabel{"attention_item_id": label}}, nil
	}
	if ex.Action.Name == sms.ActionOpenJob {
		objective, _ := ex.Action.Params["objective"].(string)
		if !who.identity.Verified() && mentionsSensitive(objective) {
			return shadway.Result{Err: refuseUnverified}, nil
		}
		jobID, err := c.jobs.OpenJob(ctx, OpenJobRequest{
			OrgID: who.scope.OrgID, Mode: who.scope.Mode, IntakeMandateID: who.scope.MandateID,
			Conversation: who.conv, SenderVerified: who.identity.Verified(), Objective: objective,
			Origin: "handoff:" + ex.IdempotencyKey,
		})
		if errors.Is(err, ErrHandoffDeclined) {
			return shadway.Result{Err: "sms_open_job_declined"}, nil
		}
		if err != nil {
			return shadway.Result{}, err
		}
		return shadway.Result{OK: true, Output: map[string]any{"job_id": jobID}, OutputLabels: trusted}, nil
	}

	jobID, _ := ex.Action.Params["job_id"].(string)
	note, _ := ex.Action.Params["note"].(string)
	if !who.identity.Verified() && mentionsSensitive(note) {
		return shadway.Result{Err: refuseUnverified}, nil
	}
	open, err := c.store.ListContactOpenJobs(ctx, who.conv.ContactID, who.scope.OrgID, who.scope.Mode)
	if err != nil {
		return shadway.Result{}, err
	}
	if !slices.ContainsFunc(open, func(j storage.ContactJob) bool { return j.MandateID == jobID }) {
		return shadway.Result{Err: "sms_job_not_linked_to_contact"}, nil
	}
	if err := c.jobs.AttachToJob(ctx, AttachRequest{
		OrgID: who.scope.OrgID, Mode: who.scope.Mode, IntakeMandateID: who.scope.MandateID,
		Conversation: who.conv, JobID: jobID, Note: note, Origin: "handoff:" + ex.IdempotencyKey,
	}); err != nil {
		return shadway.Result{}, err
	}
	return shadway.Result{OK: true, Output: map[string]any{"job_id": jobID}, OutputLabels: trusted}, nil
}

func (c *channel) clock() time.Time {
	if c.now == nil {
		return time.Now().UTC()
	}
	return c.now()
}
