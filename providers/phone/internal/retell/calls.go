package retell

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// CreateCallRequest places one outbound call. FromNumber and ToNumber are E.164;
// OverrideAgentID/Version pin the deployment's voice agent for this call;
// Metadata carries Shadway's operation id so an ambiguous placement can be
// adopted from a webhook that echoes it; DynamicVariables is the compiled call
// context handed to the voice agent.
type CreateCallRequest struct {
	FromNumber           string            `json:"from_number"`
	ToNumber             string            `json:"to_number"`
	OverrideAgentID      string            `json:"override_agent_id,omitempty"`
	OverrideAgentVersion *int              `json:"override_agent_version,omitempty"`
	Metadata             map[string]string `json:"metadata,omitempty"`
	DynamicVariables     *CallVariables    `json:"retell_llm_dynamic_variables,omitempty"`
	// CustomSIPHeaders ride the outbound INVITE. The SIP trunk's auth scheme may
	// require one (Telnyx credential auth needs X-Telnyx-Username) — without it
	// the trunk rejects the call as telephony_provider_permission_denied.
	CustomSIPHeaders map[string]string `json:"custom_sip_headers,omitempty"`
	// AgentOverride adjusts the agent for this call only (the workspace's
	// voice), without changing the saved agent.
	AgentOverride *AgentOverride `json:"agent_override,omitempty"`
}

// AgentOverride is the per-call partial agent configuration.
type AgentOverride struct {
	Agent AgentSettings `json:"agent"`
}

// AgentSettings are the agent fields a call may override.
type AgentSettings struct {
	VoiceID string `json:"voice_id,omitempty"`
}

// clearEncodedJSON marks a create-call body for zeroing once the request is
// done. A call may carry a broker-materialized projection in its dynamic
// variables, and the encoded body is the last place that value exists outside
// the broker.
func (CreateCallRequest) clearEncodedJSON() {}

// Call is the subset of Retell's call object the provider reads.
type Call struct {
	CallID         string       `json:"call_id"`
	CallStatus     string       `json:"call_status"`
	StartTimestamp *int64       `json:"start_timestamp"`
	EndTimestamp   *int64       `json:"end_timestamp"`
	DurationMs     *int64       `json:"duration_ms"`
	CallCost       *CallCost    `json:"call_cost"`
	CallAnalysis   CallAnalysis `json:"call_analysis"`
	RecordingURL   string       `json:"recording_url"`
}

// CallCost is Retell's bundled call total. CombinedCost is in cents; product
// components are intentionally not copied because the combined total includes
// them and recording both would double-count provider COGS.
type CallCost struct {
	CombinedCost json.Number `json:"combined_cost"`
}

// CreateCall places an outbound call and returns the created call object,
// including its id and initial status (registered). Retell has no idempotency
// header, so the caller must guarantee at-most-once dispatch itself.
func (c *Client) CreateCall(ctx context.Context, req CreateCallRequest) (Call, error) {
	var out Call
	if err := c.do(ctx, http.MethodPost, "/v2/create-phone-call", req, &out); err != nil {
		return Call{}, err
	}
	return out, nil
}

// GetCall reads one call by its id.
func (c *Client) GetCall(ctx context.Context, callID string) (Call, error) {
	var out Call
	if err := c.do(ctx, http.MethodGet, "/v2/get-call/"+url.PathEscape(callID), nil, &out); err != nil {
		return Call{}, err
	}
	return out, nil
}

// UpdateLiveCallRequest is the wire body of /v2/update-live-call: field
// overrides applied to the running call, and live-agent control. Retell nests
// these under two objects; both are optional and an omitted object leaves that
// facet unchanged. An empty request is a no-op the caller should not send.
type UpdateLiveCallRequest struct {
	FieldsToOverride *LiveFieldOverrides `json:"fields_to_override,omitempty"`
	CallControl      *LiveCallControl    `json:"call_control,omitempty"`
}

// LiveFieldOverrides overrides fields on the running call. OverrideDynamicVariables
// is a delta merged into the call's dynamic variables: only the keys to change
// need be set, and all values are strings.
type LiveFieldOverrides struct {
	OverrideDynamicVariables map[string]string `json:"override_dynamic_variables,omitempty"`
}

// LiveCallControl drives the live agent. AdditionalContext is free-form text
// Retell appends to the transcript with role "injected" and feeds into the next
// response; Retell requires it non-empty, so an empty context must be omitted.
// TriggerResponse asks the agent to speak to the change on its next turn rather
// than only reflect it silently; only true has any effect.
type LiveCallControl struct {
	AdditionalContext string `json:"additional_context,omitempty"`
	TriggerResponse   bool   `json:"trigger_response,omitempty"`
}

// UpdateLiveCall pushes updated authority and context onto a live call, so a
// mandate amendment binds the in-flight interaction rather than only the next
// one. A call that already ended returns 404, which the caller reads as "nothing
// live to update", not a failure.
func (c *Client) UpdateLiveCall(ctx context.Context, callID string, req UpdateLiveCallRequest) error {
	return c.do(ctx, http.MethodPatch, "/v2/update-live-call/"+url.PathEscape(callID), req, nil)
}

// StopCall ends a live call. It is idempotent for the driver's purposes: a call
// that already ended (404 or an already-terminal state) is the desired end state,
// which the caller treats as success rather than retrying.
func (c *Client) StopCall(ctx context.Context, callID string) error {
	return c.do(ctx, http.MethodPost, "/v2/stop-call/"+url.PathEscape(callID), nil, nil)
}

// DeleteCall deletes a call and its data (recording, transcript, analysis) from
// Retell. A call Retell no longer holds answers 404, which is what the caller
// wants. Retell also answers 422 for an asset it can't find, but 422 covers
// requests it refused too, so that one counts as gone only once a read of the
// call confirms it.
func (c *Client) DeleteCall(ctx context.Context, callID string) error {
	err := c.do(ctx, http.MethodDelete, "/v2/delete-call/"+url.PathEscape(callID), nil, nil)
	if IsNotFound(err) {
		return nil
	}
	if Status(err) == http.StatusUnprocessableEntity {
		if _, getErr := c.GetCall(ctx, callID); IsNotFound(getErr) {
			return nil
		}
	}
	return err
}

// ListenLiveCall opens a receive-only audio session on a live call and returns
// Retell's session descriptor (access token, transport, participant id, media
// URL, ICE servers) verbatim. The browser SDK joins the audio with it; the
// token is scoped to this call, so no account key leaves the server.
func (c *Client) ListenLiveCall(ctx context.Context, callID string) (json.RawMessage, error) {
	var out json.RawMessage
	if err := c.do(ctx, http.MethodPost, "/v2/listen-live-call/"+url.PathEscape(callID), struct{}{}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// TakeOverLiveCall hands a live call from the agent to the listening
// participant. It is irreversible: the agent stops for the rest of the call.
func (c *Client) TakeOverLiveCall(ctx context.Context, callID, participantID string) error {
	body := struct {
		ParticipantID string `json:"participant_id"`
	}{ParticipantID: participantID}
	return c.do(ctx, http.MethodPost, "/v2/take-over-live-call/"+url.PathEscape(callID), body, nil)
}

// Voice is one voice the account can use.
type Voice struct {
	VoiceID         string `json:"voice_id"`
	VoiceName       string `json:"voice_name"`
	Provider        string `json:"provider"`
	Gender          string `json:"gender"`
	Accent          string `json:"accent"`
	Age             string `json:"age"`
	PreviewAudioURL string `json:"preview_audio_url"`
}

// ListVoices reads every voice the account can use.
func (c *Client) ListVoices(ctx context.Context) ([]Voice, error) {
	var out []Voice
	if err := c.do(ctx, http.MethodGet, "/list-voices", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}
