package phone

import (
	"context"
	"encoding/json"

	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// Monitor is what a person can do to a live call from the app: listen in,
// take it over, end it, or pass the agent a private note. The app checks who
// may act before calling it; Monitor only holds the vendor key.
type Monitor interface {
	// Listen opens a receive-only audio session and returns the vendor's
	// session descriptor for the browser SDK, opaque to the app.
	Listen(ctx context.Context, callID string) (json.RawMessage, error)
	// TakeOver hands the call from the agent to the listening participant.
	// Irreversible.
	TakeOver(ctx context.Context, callID, participantID string) error
	// Stop ends the call for everyone.
	Stop(ctx context.Context, callID string) error
	// Note adds context the agent reads before its next turn without forcing
	// it to speak, so it works the note in at a natural point.
	Note(ctx context.Context, callID, text string) error
	// NotFound reports whether an error means the call is not (or no longer)
	// live.
	NotFound(err error) bool
}

// Monitor returns the person-facing live-call controls.
func (p *Provider) Monitor() Monitor {
	return &monitor{client: p.client}
}

type monitor struct {
	client *retell.Client
}

func (m *monitor) Listen(ctx context.Context, callID string) (json.RawMessage, error) {
	return m.client.ListenLiveCall(ctx, callID)
}

func (m *monitor) TakeOver(ctx context.Context, callID, participantID string) error {
	return m.client.TakeOverLiveCall(ctx, callID, participantID)
}

func (m *monitor) Stop(ctx context.Context, callID string) error {
	return m.client.StopCall(ctx, callID)
}

func (m *monitor) Note(ctx context.Context, callID, text string) error {
	return m.client.UpdateLiveCall(ctx, callID, retell.UpdateLiveCallRequest{
		CallControl: &retell.LiveCallControl{AdditionalContext: text},
	})
}

func (m *monitor) NotFound(err error) bool { return retell.IsNotFound(err) }
