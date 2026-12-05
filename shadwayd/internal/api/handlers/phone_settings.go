package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

// weekdays orders the calling days the way the settings bitmask counts them,
// bit 0 = Sunday.
var weekdays = []gen.CallingHoursDays{
	gen.CallingDaySunday, gen.CallingDayMonday, gen.CallingDayTuesday, gen.CallingDayWednesday,
	gen.CallingDayThursday, gen.CallingDayFriday, gen.CallingDaySaturday,
}

func (s *Server) GetPhoneSettings(ctx context.Context, _ gen.GetPhoneSettingsRequestObject) (gen.GetPhoneSettingsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	view, err := s.phoneSettings.Get(ctx, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetPhoneSettings200JSONResponse{PhoneSettingsResponseJSONResponse: gen.PhoneSettingsResponseJSONResponse{
		Body: phoneSettingsView(view, p.Mode),
	}}, nil
}

func (s *Server) UpdatePhoneSettings(ctx context.Context, req gen.UpdatePhoneSettingsRequestObject) (gen.UpdatePhoneSettingsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "change how calls work"); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "Send at least one setting to change.")
	}
	change := service.PhoneSettingsChange{RecordCalls: req.Body.RecordCalls, VoiceID: req.Body.Voice}
	if req.Body.RetentionDays != nil {
		days := int(*req.Body.RetentionDays)
		change.RetentionDays = &days
	}
	if h := req.Body.CallingHours; h != nil {
		start, err := clockMinutes(h.Start)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "Use HH:MM for the start time.").WithParam("calling_hours.start")
		}
		end, err := clockMinutes(h.End)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "Use HH:MM for the end time.").WithParam("calling_hours.end")
		}
		mask := 0
		for _, d := range h.Days {
			for i, w := range weekdays {
				if d == w {
					mask |= 1 << i
				}
			}
		}
		change.HoursStart, change.HoursEnd, change.Weekdays = &start, &end, &mask
	}
	view, err := s.phoneSettings.Update(ctx, p.OrgID, p.Mode, p.ActorID, change)
	if err != nil {
		if errors.Is(err, service.ErrPhoneSettingsInvalid) {
			msg := strings.TrimPrefix(err.Error(), service.ErrPhoneSettingsInvalid.Error()+": ")
			return nil, apierror.New(apierror.CodeInvalidParameter, strings.ToUpper(msg[:1])+msg[1:]+".")
		}
		return nil, apierror.Internal(err)
	}
	return gen.UpdatePhoneSettings200JSONResponse{PhoneSettingsResponseJSONResponse: gen.PhoneSettingsResponseJSONResponse{
		Body: phoneSettingsView(view, p.Mode),
	}}, nil
}

func phoneSettingsView(v service.PhoneSettingsView, mode string) gen.PhoneSettings {
	st := v.Settings
	days := make([]gen.CallingHoursDays, 0, 7)
	for i, w := range weekdays {
		if st.Weekdays&(1<<i) != 0 {
			days = append(days, w)
		}
	}
	voices := make([]gen.PhoneVoice, len(v.Voices))
	for i, voice := range v.Voices {
		voices[i] = gen.PhoneVoice{
			Id: voice.ID, Name: voice.Name, Gender: voice.Gender, Description: voice.Description,
			PreviewUrl: optStr(voice.PreviewURL),
		}
	}
	return gen.PhoneSettings{
		Object: gen.PhoneSettingsObjectPhoneSettings, RecordCalls: st.RecordCalls,
		CallingHours:  gen.CallingHours{Start: clockString(st.HoursStart), End: clockString(st.HoursEnd), Days: days},
		Voice:         optStr(st.VoiceID),
		RetentionDays: gen.PhoneSettingsRetentionDays(st.RetentionDays), Voices: voices,
		UpdatedAt: optTime(st.UpdatedAt), Livemode: mode == "live",
	}
}

// clockMinutes parses HH:MM (24:00 allowed as the end of day) into minutes
// from midnight.
func clockMinutes(s string) (int, error) {
	var h, m int
	if _, err := fmt.Sscanf(s, "%d:%d", &h, &m); err != nil || h < 0 || m < 0 || m > 59 || h > 24 || (h == 24 && m != 0) {
		return 0, fmt.Errorf("not a time: %q", s)
	}
	return h*60 + m, nil
}

func clockString(minutes int) string {
	return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
}
