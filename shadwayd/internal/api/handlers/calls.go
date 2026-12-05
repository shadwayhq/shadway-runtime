package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) ListCalls(ctx context.Context, req gen.ListCallsRequestObject) (gen.ListCallsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	filter := storage.CallFilter{
		MandateID: derefStr(req.Params.Mandate), ContactID: derefStr(req.Params.Contact),
		PhoneNumberID: derefStr(req.Params.PhoneResource),
	}
	page, err := s.calls.List(ctx, p.OrgID, p.Mode, filter, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Call, len(page.Calls))
	for i, c := range page.Calls {
		data[i] = callView(service.CallDetail{Call: c}, false)
	}
	return gen.ListCalls200JSONResponse{CallListResponseJSONResponse: gen.CallListResponseJSONResponse{
		Body: gen.CallList{Object: gen.CallListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

func (s *Server) GetCall(ctx context.Context, req gen.GetCallRequestObject) (gen.GetCallResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	d, err := s.calls.Get(ctx, p.OrgID, p.Mode, req.CallId)
	if err != nil {
		return nil, callError(err)
	}
	return gen.GetCall200JSONResponse{CallResponseJSONResponse: gen.CallResponseJSONResponse{Body: CallView(d)}}, nil
}

func (s *Server) GetCallRecording(ctx context.Context, req gen.GetCallRecordingRequestObject) (gen.GetCallRecordingResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	download := req.Params.Download != nil && *req.Params.Download
	link, err := s.calls.Recording(ctx, p.OrgID, p.Mode, req.CallId, download)
	if err != nil {
		return nil, callError(err)
	}
	return gen.GetCallRecording200JSONResponse{CallRecordingResponseJSONResponse: gen.CallRecordingResponseJSONResponse{
		Body: gen.CallRecording{
			Object: gen.CallRecordingObjectCallRecording, Call: req.CallId, Url: link.URL, ExpiresAt: link.ExpiresAt,
		},
	}}, nil
}

func (s *Server) CreateCallNote(ctx context.Context, req gen.CreateCallNoteRequestObject) (gen.CreateCallNoteResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "A note is required.").WithParam("body")
	}
	note, err := s.calls.AddNote(ctx, p.OrgID, p.Mode, p.ActorID, "", req.CallId, req.Body.Body)
	if err != nil {
		return nil, callError(err)
	}
	return gen.CreateCallNote200JSONResponse{CallNoteResponseJSONResponse: gen.CallNoteResponseJSONResponse{Body: noteView(note)}}, nil
}

func (s *Server) StartCallListen(ctx context.Context, req gen.StartCallListenRequestObject) (gen.StartCallListenResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := s.calls.Listen(ctx, p.OrgID, p.Mode, p.ActorID, req.CallId)
	if err != nil {
		return nil, callError(err)
	}
	var session map[string]any
	if err := json.Unmarshal(raw, &session); err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.StartCallListen200JSONResponse{CallListenSessionResponseJSONResponse: gen.CallListenSessionResponseJSONResponse{
		Body: gen.CallListenSession{
			Object: gen.CallListenSessionObjectCallListenSession, Call: req.CallId,
			Provider: gen.Retell, Session: session,
		},
	}}, nil
}

func (s *Server) TakeOverCall(ctx context.Context, req gen.TakeOverCallRequestObject) (gen.TakeOverCallResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "A participant id is required.").WithParam("participant_id")
	}
	if _, err := s.calls.TakeOver(ctx, p.OrgID, p.Mode, p.ActorID, req.CallId, req.Body.ParticipantId); err != nil {
		return nil, callError(err)
	}
	d, err := s.calls.Get(ctx, p.OrgID, p.Mode, req.CallId)
	if err != nil {
		return nil, callError(err)
	}
	return gen.TakeOverCall200JSONResponse{CallResponseJSONResponse: gen.CallResponseJSONResponse{Body: CallView(d)}}, nil
}

func (s *Server) EndCall(ctx context.Context, req gen.EndCallRequestObject) (gen.EndCallResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.calls.End(ctx, p.OrgID, p.Mode, p.ActorID, req.CallId); err != nil && !errors.Is(err, service.ErrCallNotLive) {
		return nil, callError(err)
	}
	d, err := s.calls.Get(ctx, p.OrgID, p.Mode, req.CallId)
	if err != nil {
		return nil, callError(err)
	}
	return gen.EndCall200JSONResponse{CallResponseJSONResponse: gen.CallResponseJSONResponse{Body: CallView(d)}}, nil
}

// callError maps the call service's refusals onto the wire.
func callError(err error) error {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such call.")
	case errors.Is(err, service.ErrCallNotLive):
		return apierror.New(apierror.CodeInvalidState, "This call isn't live.")
	case errors.Is(err, service.ErrCallTakenOver):
		return apierror.New(apierror.CodeInvalidState, "Someone took this call over, so Shadway is no longer on it.")
	case errors.Is(err, service.ErrCallSensitive):
		return apierror.New(apierror.CodeInvalidState, "This call handles private information, so its audio isn't shown.")
	case errors.Is(err, service.ErrRecordingUnavailable):
		return apierror.New(apierror.CodeResourceMissing, "This call has no recording to play.")
	case errors.Is(err, service.ErrCallNoteInvalid):
		return apierror.New(apierror.CodeInvalidParameter, "A note must be 1 to 500 characters.").WithParam("body")
	case errors.Is(err, service.ErrCallsUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Calls aren't set up on this deployment.")
	default:
		return apierror.Internal(err)
	}
}

// CallView renders a call with its transcript and notes, as retrieve and the
// live stream return it.
func CallView(d service.CallDetail) gen.Call { return callView(d, true) }

func callView(d service.CallDetail, full bool) gen.Call {
	c := d.Call
	v := gen.Call{
		Id: c.ID, Object: gen.CallObjectCall,
		Mandate: optStr(c.MandateID), Contact: optStr(c.ContactID), PhoneResource: optStr(c.PhoneNumberID),
		Direction: gen.CallDirection(c.Direction), Status: callStatus(c), From: c.From, To: c.To,
		Objective: d.Objective, Summary: c.Summary, Voicemail: c.Voicemail,
		EndReason: callEndReason(c), Consent: gen.CallConsent(c.Consent), ConsentAtMs: optInt32(c.ConsentAtMs),
		Recording: callRecording(c), CreatedAt: c.AttemptedAt.UTC(),
		StartedAt: optTime(c.StartedAt), EndedAt: optTime(c.EndedAt), DurationMs: optInt64(c.DurationMs),
		TakenOverBy: optStr(c.TakenOverBy), TakenOverAt: optTime(c.TakenOverAt), EndedBy: optStr(c.EndedBy),
		RetainUntil: optTime(c.RetainUntil), Livemode: c.Mode == "live",
	}
	if !full {
		return v
	}
	items := make([]gen.CallTranscriptItem, len(d.Transcript.Items))
	for i, it := range d.Transcript.Items {
		items[i] = gen.CallTranscriptItem{
			Kind: gen.CallTranscriptItemKind(it.Kind), StartMs: int(it.StartMs),
			Text: optStr(it.Text), Action: optStr(it.Action), Status: optStr(it.Status), Agreed: it.Agreed,
		}
		if it.Speaker != "" {
			sp := gen.CallTranscriptItemSpeaker(it.Speaker)
			items[i].Speaker = &sp
		}
		if it.EndMs > 0 {
			end := int(it.EndMs)
			items[i].EndMs = &end
		}
		if it.Withheld {
			withheld := true
			items[i].Withheld = &withheld
		}
	}
	notes := make([]gen.CallNote, len(d.Notes))
	for i, n := range d.Notes {
		notes[i] = noteView(n)
	}
	v.Transcript, v.Notes = &items, &notes
	return v
}

func noteView(n storage.CallNote) gen.CallNote {
	return gen.CallNote{
		Id: n.ID, Object: gen.CallNoteObjectCallNote, Call: n.CallID, Author: n.AuthorActor, Body: n.Body,
		AtMs: optInt32(n.AtMs), CreatedAt: n.CreatedAt.UTC(), Delivered: n.DeliveredAt != nil,
	}
}

// callStatus folds the transport lifecycle into what a person reads.
func callStatus(c storage.Call) gen.CallStatus {
	switch c.Status {
	case storage.CallOngoing:
		if c.EndedAt != nil {
			return gen.CallStatusEnded
		}
		return gen.CallStatusLive
	case storage.CallEnded:
		return gen.CallStatusEnded
	case storage.CallNotConnected:
		return gen.CallStatusNotConnected
	case storage.CallError, storage.CallRejected:
		return gen.CallStatusFailed
	default:
		return gen.CallStatusConnecting
	}
}

// callEndReason normalizes the vendor's disconnection reason. A person who
// ended the call from the app wins over the vendor's "manually stopped".
func callEndReason(c storage.Call) *gen.CallEndReason {
	if c.EndedAt == nil && c.EndReason == "" {
		return nil
	}
	r := gen.CallEndReasonOther
	switch {
	case c.EndedBy != "":
		r = gen.CallEndReasonEndedByPerson
	case c.Voicemail || c.EndReason == "voicemail_reached":
		r = gen.CallEndReasonVoicemail
	case c.EndReason == "user_hangup":
		r = gen.CallEndReasonHungUp
	case c.EndReason == "agent_hangup":
		r = gen.CallEndReasonShadwayEnded
	case c.EndReason == "dial_no_answer" || c.EndReason == "user_declined":
		r = gen.CallEndReasonNoAnswer
	case c.EndReason == "dial_busy":
		r = gen.CallEndReasonBusy
	case c.EndReason == "invalid_destination":
		r = gen.CallEndReasonInvalidNumber
	case c.EndReason == "max_duration_reached":
		r = gen.CallEndReasonTooLong
	case c.EndReason == "manual_stopped" || c.EndReason == "call_take_over":
		r = gen.CallEndReasonEndedByPerson
	case strings.HasPrefix(c.EndReason, "error_") || strings.HasPrefix(c.EndReason, "telephony_") ||
		c.EndReason == "dial_failed" || c.EndReason == "sip_routing_error":
		r = gen.CallEndReasonFailed
	}
	return &r
}

func callRecording(c storage.Call) gen.CallRecordingState {
	switch c.RecordingStatus {
	case storage.RecordingPending:
		return gen.CallRecordingStateProcessing
	case storage.RecordingStored:
		return gen.CallRecordingStateAvailable
	case storage.RecordingDeclined:
		return gen.CallRecordingStateNotKept
	case storage.RecordingWithheld:
		return gen.CallRecordingStatePrivate
	case storage.RecordingDeleted:
		return gen.CallRecordingStateDeleted
	case storage.RecordingFailed:
		return gen.CallRecordingStateFailed
	}
	if c.Sensitive {
		return gen.CallRecordingStatePrivate
	}
	return gen.CallRecordingStateNone
}

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func optInt32(n *int32) *int {
	if n == nil {
		return nil
	}
	v := int(*n)
	return &v
}

func optInt64(n *int64) *int {
	if n == nil {
		return nil
	}
	v := int(*n)
	return &v
}
