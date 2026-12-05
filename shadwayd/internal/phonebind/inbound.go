package phonebind

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// VerifyInbound verifies a Retell inbound-decision delivery's signature. The
// caller reads the raw body before any parsing, exactly as for the async edge.
func (b *Binding) VerifyInbound(ctx context.Context, hdr http.Header, body []byte, now time.Time) error {
	return b.provider.VerifyWebhook(ctx, hdr, body, now)
}

// VerifyCommit verifies a Retell custom-function delivery's signature. The commit
// gate signs with the same Retell key as every other webhook, so it reuses the same
// verification before the request is parsed or gated.
func (b *Binding) VerifyCommit(ctx context.Context, hdr http.Header, body []byte, now time.Time) error {
	return b.provider.VerifyWebhook(ctx, hdr, body, now)
}

// VerifyAction verifies a Retell action custom-function delivery's signature. The
// action gate signs with the same Retell key as every other webhook, so it reuses
// the same verification before the request is parsed, correlated, or authorized.
func (b *Binding) VerifyAction(ctx context.Context, hdr http.Header, body []byte, now time.Time) error {
	return b.provider.VerifyWebhook(ctx, hdr, body, now)
}

// ResolveCommitOperation resolves a commit request to the root operation that owns
// the live call. A call with no owning operation returns ErrNotFound.
func (b *Binding) ResolveCommitOperation(ctx context.Context, call phone.CommitCall) (storage.Operation, error) {
	return b.resolveCallOperation(ctx, call.CallID, call.OperationID)
}

// ResolveActionOperation resolves a live-action request to the root operation that
// owns the call, the operation whose mandate and grants authorize the action.
func (b *Binding) ResolveActionOperation(ctx context.Context, call phone.ActionRequest) (storage.Operation, error) {
	return b.resolveCallOperation(ctx, call.CallID, call.OperationID)
}

// VerifyRequestInput verifies a Retell request_input custom-function delivery's
// signature, reusing the shared Retell webhook verification.
func (b *Binding) VerifyRequestInput(ctx context.Context, hdr http.Header, body []byte, now time.Time) error {
	return b.provider.VerifyWebhook(ctx, hdr, body, now)
}

// ResolveRequestInputOperation resolves a live input request to the root operation
// that owns the call, the operation the input need is opened against.
func (b *Binding) ResolveRequestInputOperation(ctx context.Context, call phone.RequestInputRequest) (storage.Operation, error) {
	return b.resolveCallOperation(ctx, call.CallID, call.OperationID)
}

// resolveCallOperation correlates a live call to its root operation. It prefers the
// provider call id and falls back to the execution key the placement wrote into call
// metadata, so a request that arrives before the call id was adopted still
// correlates. A call with no owning operation returns ErrNotFound.
func (b *Binding) resolveCallOperation(ctx context.Context, callID, operationID string) (storage.Operation, error) {
	if callID != "" {
		if pc, err := b.store.GetPhoneCallByProviderID(ctx, callID); err == nil && pc.RootOperationID != "" {
			return b.store.GetOperation(ctx, pc.RootOperationID)
		}
	}
	if operationID != "" {
		if pc, err := b.store.GetPhoneCall(ctx, operationID); err == nil && pc.RootOperationID != "" {
			return b.store.GetOperation(ctx, pc.RootOperationID)
		}
	}
	return storage.Operation{}, storage.ErrNotFound
}

// DecideInbound answers an inbound call on any of a workspace's numbers. It
// records the call, finds the job the caller belongs to (the one open job that
// called them, or the one last texting with them; a caller several open jobs
// called is answered with no job rather than a guess), and returns the pinned
// voice agent with the workspace's voice, the number's greeting, and what the
// call is about. A number the workspace no longer holds rejects (fail-closed).
func (b *Binding) DecideInbound(ctx context.Context, call phone.InboundCall) (phone.InboundDecision, error) {
	pn, err := b.store.GetPhoneNumberByE164(ctx, call.ToNumber)
	if errors.Is(err, storage.ErrNotFound) {
		return phone.InboundDecision{}, nil
	}
	if err != nil {
		return phone.InboundDecision{}, err
	}
	switch pn.AssignmentStatus {
	case storage.PhoneProvisioning, storage.PhoneReleased:
		return phone.InboundDecision{}, nil
	}
	settings, err := b.store.GetPhoneSettings(ctx, pn.OrgID, pn.Mode)
	if err != nil {
		return phone.InboundDecision{}, err
	}
	org, err := b.store.GetOrganization(ctx, pn.OrgID)
	if err != nil {
		return phone.InboundDecision{}, err
	}
	job, err := b.store.OpenJobForCaller(ctx, pn.OrgID, pn.Mode, call.FromNumber)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return phone.InboundDecision{}, err
	}
	if call.CallID != "" {
		if _, err := b.store.RecordInboundCall(ctx, storage.InboundCall{
			ProviderCallID: call.CallID, OrgID: pn.OrgID, Mode: pn.Mode, AgentID: pn.AssignedAgentID,
			PhoneNumberID: pn.ID, From: call.FromNumber, To: call.ToNumber, MandateID: job.MandateID,
			At: b.clock.Now().UTC(),
		}); err != nil {
			return phone.InboundDecision{}, err
		}
	}
	vars := map[string]string{
		"company_name": org.Name,
		"record_calls": "no",
		"objective":    inboundObjective(pn.InboundMode, job),
	}
	if settings.RecordCalls {
		vars["record_calls"] = "yes"
	}
	voice := settings.VoiceID
	if voice == "" {
		voice = DefaultVoiceID
	}
	return phone.InboundDecision{
		OverrideAgentID:      b.voiceAgentID,
		OverrideAgentVersion: b.voiceAgentVersion,
		DynamicVariables:     vars,
		Metadata: map[string]string{
			"shadway_phone_number_id": pn.ID,
			"shadway_agent_id":        pn.AssignedAgentID,
			"shadway_mandate_id":      job.MandateID,
		},
		VoiceID:      voice,
		BeginMessage: inboundGreeting(pn, org.Name),
	}, nil
}

// inboundObjective is what Shadway sets out to do on a call it answers. A
// caller with an open job gets that job's context; anyone else gets a
// message taken. Shadway never commits to anything on a call it answered
// without the shadway_commit check, same as on calls it places.
func inboundObjective(mode string, job storage.CallerJob) string {
	if mode == storage.InboundVoicemail {
		return "Take a message: who is calling, how to reach them, and what it's about. Don't promise anything."
	}
	if job.MandateID == "" {
		return "Someone called the company. Find out who they are and what they need, answer simple questions only if you know the answer, and take a message so the right person can follow up. Don't promise anything."
	}
	return "Someone is calling back about this work: " + job.Objective +
		". Find out what they need and help with it. Take a clear message for anything you can't settle on this call."
}

// inboundGreeting is the first thing Shadway says: the number's own greeting,
// or a plain one that says who answered and that it is an AI.
func inboundGreeting(pn storage.PhoneNumber, company string) string {
	if pn.Greeting != "" {
		return pn.Greeting
	}
	if company == "" {
		return "Hi, I'm Shadway, an AI assistant. How can I help?"
	}
	return "Hi, you've reached " + company + ". I'm Shadway, an AI assistant for " + company + ". How can I help?"
}
