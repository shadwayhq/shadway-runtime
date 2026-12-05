package retell

import (
	"encoding/json"
	"fmt"
)

// Event is the parsed shape of a Retell call-event webhook delivery: an event
// name and the call object it concerns. Retell delivers call_started,
// call_ended, and call_analyzed on this webhook (distinct from the synchronous
// inbound-call decision hook, which carries no call object).
type Event struct {
	Event string    `json:"event"`
	Call  EventCall `json:"call"`
	// Transcript is transcript_updated's live transcript, which Retell sends
	// beside the call object rather than inside it (call_ended carries it in
	// the call). Read through [Event.CallTranscript].
	Transcript []TranscriptItem `json:"transcript_with_tool_calls"`
}

// CallTranscript is the event's transcript wherever Retell put it: inside the
// call object, or beside it on a live transcript_updated.
func (e Event) CallTranscript() []TranscriptItem {
	if len(e.Call.Transcript) > 0 {
		return e.Call.Transcript
	}
	return e.Transcript
}

// EventCall is the subset of the webhook's call object the translator reads.
// Metadata echoes back what CreateCall set, including Shadway's operation id.
type EventCall struct {
	CallID           string            `json:"call_id"`
	CallStatus       string            `json:"call_status"`
	StartTimestamp   *int64            `json:"start_timestamp"`
	EndTimestamp     *int64            `json:"end_timestamp"`
	DurationMs       *int64            `json:"duration_ms"`
	Direction        string            `json:"direction"`
	FromNumber       string            `json:"from_number"`
	ToNumber         string            `json:"to_number"`
	Metadata         map[string]string `json:"metadata"`
	DisconnectReason string            `json:"disconnection_reason"`
	CallAnalysis     CallAnalysis      `json:"call_analysis"`
	RecordingURL     string            `json:"recording_url"`
	// Transcript is the conversation woven with tool calls. Retell resends the
	// whole list on every transcript_updated and on call_ended, revising the turn
	// still in progress, so a consumer replaces rather than appends.
	Transcript []TranscriptItem `json:"transcript_with_tool_calls"`
}

// CallAnalysis is Retell's post-call analysis, present on call_analyzed.
type CallAnalysis struct {
	CallSummary string `json:"call_summary"`
	InVoicemail bool   `json:"in_voicemail"`
}

// TranscriptItem is one entry of transcript_with_tool_calls. Role selects the
// variant: agent and user turns carry Content and Words; tool_call_invocation
// carries ToolCallID, Name and Arguments (stringified JSON); tool_call_result
// carries ToolCallID, Content and Successful; injected carries Content and
// TimeSec. Other roles (dtmf, node_transition, sms) are read and ignored.
type TranscriptItem struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	Words      []TranscriptWord `json:"words"`
	ToolCallID string           `json:"tool_call_id"`
	Name       string           `json:"name"`
	Arguments  string           `json:"arguments"`
	Successful *bool            `json:"successful"`
	TimeSec    *float64         `json:"time_sec"`
}

// TranscriptWord is one word's timing, in seconds from the call's start.
type TranscriptWord struct {
	Word  string  `json:"word"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// ParseEvent decodes a raw webhook body. It is called only AFTER the signature
// has been verified, so a decode failure here is a malformed authentic delivery.
func ParseEvent(body []byte) (Event, error) {
	var ev Event
	if err := json.Unmarshal(body, &ev); err != nil {
		return Event{}, fmt.Errorf("phone: decode webhook event: %w", err)
	}
	if ev.Event == "" {
		return Event{}, fmt.Errorf("phone: webhook event has no event type")
	}
	return ev, nil
}
