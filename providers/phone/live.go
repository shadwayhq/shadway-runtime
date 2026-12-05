package phone

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// LiveUpdate is the mid-call authority push a durable driver applies to a live
// call: the refreshed guardrails as dynamic variables, optional context, and
// whether the agent should speak to the change on its next turn rather than only
// reflect it silently.
type LiveUpdate struct {
	DynamicVariables  map[string]string
	AdditionalContext string
	TriggerResponse   bool
}

// LiveControl is the mid-call vendor surface a durable operation driver needs:
// end a live call, push refreshed authority onto it, and read its current state
// for reconciliation. It is the public face of the internal Retell client, so a
// driver in another module drives a call without importing the vendor client.
type LiveControl interface {
	// StopCall ends a live call. A call that already ended reads as NotFound, which
	// the caller treats as the desired end state, not a failure.
	StopCall(ctx context.Context, callID string) error
	// UpdateLiveCall pushes refreshed authority and context onto a live call.
	UpdateLiveCall(ctx context.Context, callID string, update LiveUpdate) error
	// GetCall reads a call's current state for reconciliation.
	GetCall(ctx context.Context, callID string) (Call, error)
	// NotFound reports whether an error means the call is not (or no longer) live,
	// so a stop or update treats it as already-done.
	NotFound(err error) bool
	// Indeterminate reports whether an error left the effect unknown, so a
	// reconciliation read is retried rather than settled.
	Indeterminate(err error) bool
}

// CallRecords is the vendor's own copy of finished calls. Retell keeps each call's
// recording and transcript for its configured retention whatever Shadway keeps;
// a call the person never agreed to record must not live on there either.
type CallRecords interface {
	// DeleteCall deletes the vendor's copy of a call. A call already gone is not
	// an error.
	DeleteCall(ctx context.Context, callID string) error
}

// CallRecords returns the surface for deleting the vendor's copy of a call.
func (p *Provider) CallRecords() CallRecords { return p.client }

// LiveControl returns the mid-call control surface for durable phone operations,
// backed by the same Retell client the provider's actions use.
func (p *Provider) LiveControl() LiveControl {
	return &liveControl{client: p.client}
}

type liveControl struct {
	client *retell.Client
}

func (l *liveControl) StopCall(ctx context.Context, callID string) error {
	return l.client.StopCall(ctx, callID)
}

func (l *liveControl) UpdateLiveCall(ctx context.Context, callID string, u LiveUpdate) error {
	return l.client.UpdateLiveCall(ctx, callID, liveRequest(u))
}

// liveRequest shapes the driver's flat update into Retell's nested wire body. It
// sets only the facets the update carries: variable overrides go under
// fields_to_override, context and the speak trigger under call_control. Retell
// rejects an empty additional_context, so a bare TriggerResponse still rides its
// own call_control, but a context-free, trigger-free update sends neither object.
func liveRequest(u LiveUpdate) retell.UpdateLiveCallRequest {
	var req retell.UpdateLiveCallRequest
	if len(u.DynamicVariables) > 0 {
		req.FieldsToOverride = &retell.LiveFieldOverrides{OverrideDynamicVariables: u.DynamicVariables}
	}
	if u.AdditionalContext != "" || u.TriggerResponse {
		req.CallControl = &retell.LiveCallControl{
			AdditionalContext: u.AdditionalContext,
			TriggerResponse:   u.TriggerResponse,
		}
	}
	return req
}

func (l *liveControl) GetCall(ctx context.Context, callID string) (Call, error) {
	c, err := l.client.GetCall(ctx, callID)
	if err != nil {
		return Call{}, err
	}
	var providerCostCents *string
	if c.CallCost != nil && c.CallCost.CombinedCost != "" {
		amount := c.CallCost.CombinedCost.String()
		providerCostCents = &amount
	}
	return Call{
		ID: c.CallID, Status: normalizeStatus(c.CallStatus),
		StartTimestamp: c.StartTimestamp, EndTimestamp: c.EndTimestamp, DurationMs: c.DurationMs,
		ProviderCostCents: providerCostCents,
		Summary:           c.CallAnalysis.CallSummary, EvidenceRef: c.RecordingURL,
	}, nil
}

func (l *liveControl) NotFound(err error) bool      { return retell.IsNotFound(err) }
func (l *liveControl) Indeterminate(err error) bool { return retell.IsIndeterminate(err) }
