package phone

import (
	"context"
	"math"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// Call detail kinds, one per verified call-event webhook.
const (
	DetailStarted    = "started"
	DetailTranscript = "transcript"
	DetailEnded      = "ended"
	DetailAnalyzed   = "analyzed"
)

// Transcript item kinds.
const (
	// ItemSpeech is a spoken turn.
	ItemSpeech = "speech"
	// ItemTool is a tool the voice agent called, with its result once it has one.
	ItemTool = "tool"
	// ItemInjected is context the runtime pushed into the live call.
	ItemInjected = "injected"
)

// Speakers of a speech item.
const (
	SpeakerAgent  = "agent"
	SpeakerPerson = "person"
)

// CallDetail is the content of one call-event webhook: what people read about a
// call, as opposed to the compact event the planner sees. It carries the
// transcript and the recording location, so it never enters an event payload;
// the app persists it for its own call record.
type CallDetail struct {
	Kind   string
	CallID string
	// OperationID is the execution key the placement wrote into call metadata,
	// empty for an inbound call.
	OperationID string
	Status      string
	Direction   string
	From        string
	To          string
	StartedAt   *time.Time
	EndedAt     *time.Time
	DurationMs  *int64
	// EndReason is the vendor's disconnection reason, verbatim.
	EndReason    string
	Summary      string
	Voicemail    bool
	RecordingURL string
	// Transcript is the whole conversation so far, nil when the event carried
	// none. Each delivery supersedes the last: the turn in progress is revised.
	Transcript []TranscriptItem
	// Metadata is the call's metadata as placed or decided at answer time.
	Metadata map[string]string
}

// TranscriptItem is one entry of a call's transcript. Times are milliseconds
// from the start of the call.
type TranscriptItem struct {
	Kind    string
	Speaker string
	Text    string
	StartMs int64
	EndMs   int64
	// Tool, Arguments, Result and OK describe an ItemTool: the tool's name, its
	// arguments as JSON, the result it returned, and whether it succeeded. A
	// tool still running has an empty Result and a nil OK.
	Tool      string
	Arguments string
	Result    string
	OK        *bool
}

// CallObserver receives every verified call-event webhook's detail before the
// event is routed. It must be idempotent: a webhook is redelivered on failure
// and events can arrive out of order. An error fails the delivery so the
// vendor retries it.
type CallObserver interface {
	ObserveCall(ctx context.Context, detail CallDetail) error
}

// detailKinds maps Retell's event name onto the detail kind.
var detailKinds = map[string]string{
	"call_started":       DetailStarted,
	"transcript_updated": DetailTranscript,
	"call_ended":         DetailEnded,
	"call_analyzed":      DetailAnalyzed,
}

// callDetail builds the vendor-neutral detail of one webhook event.
func callDetail(kind string, call retell.EventCall) CallDetail {
	d := CallDetail{
		Kind:         kind,
		CallID:       call.CallID,
		OperationID:  call.Metadata[metadataOperationID],
		Status:       normalizeStatus(call.CallStatus),
		Direction:    callDirection(call.Direction),
		From:         call.FromNumber,
		To:           call.ToNumber,
		StartedAt:    millisTime(call.StartTimestamp),
		EndedAt:      millisTime(call.EndTimestamp),
		DurationMs:   call.DurationMs,
		EndReason:    call.DisconnectReason,
		Summary:      call.CallAnalysis.CallSummary,
		Voicemail:    call.CallAnalysis.InVoicemail,
		RecordingURL: call.RecordingURL,
		Metadata:     call.Metadata,
	}
	if call.Transcript != nil {
		d.Transcript = transcriptItems(call.Transcript)
	}
	return d
}

// transcriptItems flattens Retell's transcript into speech, tool and injected
// items. A tool call and its result arrive as two entries joined by
// tool_call_id; they become one item. Tool calls carry no time of their own, so
// each takes the end of the turn before it, which is when the agent made it.
func transcriptItems(raw []retell.TranscriptItem) []TranscriptItem {
	items := make([]TranscriptItem, 0, len(raw))
	tools := make(map[string]int, 4)
	var lastMs int64
	for _, r := range raw {
		switch r.Role {
		case "agent", "user":
			start, end := wordSpan(r.Words, lastMs)
			lastMs = end
			speaker := SpeakerAgent
			if r.Role == "user" {
				speaker = SpeakerPerson
			}
			items = append(items, TranscriptItem{Kind: ItemSpeech, Speaker: speaker, Text: r.Content, StartMs: start, EndMs: end})
		case "tool_call_invocation":
			tools[r.ToolCallID] = len(items)
			items = append(items, TranscriptItem{Kind: ItemTool, Tool: r.Name, Arguments: r.Arguments, StartMs: lastMs, EndMs: lastMs})
		case "tool_call_result":
			i, ok := tools[r.ToolCallID]
			if !ok {
				continue
			}
			items[i].Result = r.Content
			succeeded := r.Successful == nil || *r.Successful
			items[i].OK = &succeeded
		case "injected":
			at := lastMs
			if r.TimeSec != nil {
				at = secondsToMillis(*r.TimeSec)
			}
			items = append(items, TranscriptItem{Kind: ItemInjected, Text: r.Content, StartMs: at, EndMs: at})
		}
	}
	return items
}

// wordSpan is a turn's start and end from its word timings. A turn with no
// words (Retell omits them on some revisions) sits at the previous turn's end.
func wordSpan(words []retell.TranscriptWord, fallback int64) (int64, int64) {
	if len(words) == 0 {
		return fallback, fallback
	}
	return secondsToMillis(words[0].Start), secondsToMillis(words[len(words)-1].End)
}

func secondsToMillis(s float64) int64 {
	if s <= 0 || math.IsNaN(s) || math.IsInf(s, 0) {
		return 0
	}
	return int64(math.Round(s * 1000))
}

func millisTime(ms *int64) *time.Time {
	if ms == nil || *ms <= 0 {
		return nil
	}
	t := time.UnixMilli(*ms).UTC()
	return &t
}
