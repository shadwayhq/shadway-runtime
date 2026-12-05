package phone

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// The synchronous inbound-call decision hook. Unlike the asynchronous call-event
// webhook (the Translator), Retell POSTs this BEFORE a call object exists, one
// per inbound call, with a 10-second deadline, and expects a decision back: which
// agent version to run and what call context to give it. It is not a
// provider.Translator — there is no event to route — so the control plane drives
// it directly through these helpers.

// InboundCall is the parsed inbound decision request. ToNumber is the
// Shadway-owned number the call arrived on — the key the control plane resolves
// to an agent. FromNumber is the caller.
type InboundCall struct {
	// CallID is the vendor's id for the call, allocated before it connects and
	// kept across the hook's retries; the call keeps it once answered.
	CallID     string
	FromNumber string
	ToNumber   string
}

// InboundDecision is the control plane's answer for one inbound call: which
// pinned voice agent to run and the compiled call context. A zero OverrideAgentID
// means "no agent" — the fail-closed reject, since imported numbers bind no
// inbound agent for Retell to fall back to.
type InboundDecision struct {
	OverrideAgentID      string
	OverrideAgentVersion int
	DynamicVariables     map[string]string
	Metadata             map[string]string
	// VoiceID and BeginMessage adjust the agent for this call only: the
	// workspace's voice and the number's greeting. Empty keeps the agent's own.
	VoiceID      string
	BeginMessage string
}

// inboundRequest is Retell's inbound webhook body shape.
type inboundRequest struct {
	CallInbound struct {
		CallID     string `json:"call_id"`
		AgentID    string `json:"agent_id"`
		FromNumber string `json:"from_number"`
		ToNumber   string `json:"to_number"`
	} `json:"call_inbound"`
}

// inboundResponse is Retell's expected decision body shape.
type inboundResponse struct {
	CallInbound inboundResponseBody `json:"call_inbound"`
}

type inboundResponseBody struct {
	OverrideAgentID      string            `json:"override_agent_id,omitempty"`
	OverrideAgentVersion *int              `json:"override_agent_version,omitempty"`
	DynamicVariables     map[string]string `json:"dynamic_variables,omitempty"`
	Metadata             map[string]string `json:"metadata,omitempty"`
	AgentOverride        *inboundOverride  `json:"agent_override,omitempty"`
}

// inboundOverride is the per-call agent adjustment Retell accepts on the
// inbound decision.
type inboundOverride struct {
	Agent     *inboundAgent `json:"agent,omitempty"`
	RetellLLM *inboundLLM   `json:"retell_llm,omitempty"`
}

type inboundAgent struct {
	VoiceID string `json:"voice_id"`
}

type inboundLLM struct {
	BeginMessage string `json:"begin_message"`
	// StartSpeaker is "agent": on a call it answers, Shadway speaks first.
	StartSpeaker string `json:"start_speaker"`
}

// VerifyWebhook verifies a Retell delivery's signature against the provider's
// configured secret, before its body is parsed. Both the async call-event edge
// and this inbound hook use it; it returns [provider.ErrIngressNotReady] when no
// secret is available yet, which the edge maps to a retryable response.
func (p *Provider) VerifyWebhook(ctx context.Context, hdr http.Header, body []byte, now time.Time) error {
	if p.translator == nil {
		return fmt.Errorf("phone: no webhook secret configured: %w", provider.ErrIngressNotReady)
	}
	secret, err := p.translator.resolveSecret(ctx, now)
	if err != nil {
		return err
	}
	return retell.VerifyWebhook(secret, hdr.Get(signatureHeader), body, now)
}

// ParseInboundCall decodes a verified inbound decision request.
func ParseInboundCall(body []byte) (InboundCall, error) {
	var req inboundRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return InboundCall{}, fmt.Errorf("phone: decode inbound webhook: %w", err)
	}
	if req.CallInbound.ToNumber == "" {
		return InboundCall{}, fmt.Errorf("phone: inbound webhook carries no to_number")
	}
	return InboundCall{
		CallID: req.CallInbound.CallID, FromNumber: req.CallInbound.FromNumber, ToNumber: req.CallInbound.ToNumber,
	}, nil
}

// EncodeInboundResponse renders the decision as Retell's response body. A zero
// decision (no agent id) encodes an empty call_inbound — the fail-closed reject.
func EncodeInboundResponse(d InboundDecision) ([]byte, error) {
	body := inboundResponseBody{
		OverrideAgentID:  d.OverrideAgentID,
		DynamicVariables: d.DynamicVariables,
		Metadata:         d.Metadata,
	}
	if d.OverrideAgentVersion > 0 {
		v := d.OverrideAgentVersion
		body.OverrideAgentVersion = &v
	}
	if d.OverrideAgentID != "" && (d.VoiceID != "" || d.BeginMessage != "") {
		body.AgentOverride = &inboundOverride{}
		if d.VoiceID != "" {
			body.AgentOverride.Agent = &inboundAgent{VoiceID: d.VoiceID}
		}
		if d.BeginMessage != "" {
			body.AgentOverride.RetellLLM = &inboundLLM{BeginMessage: d.BeginMessage, StartSpeaker: "agent"}
		}
	}
	raw, err := json.Marshal(inboundResponse{CallInbound: body})
	if err != nil {
		return nil, fmt.Errorf("phone: encode inbound response: %w", err)
	}
	return raw, nil
}
