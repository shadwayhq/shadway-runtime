package phonebind

import (
	"context"
	"fmt"
	"time"

	"github.com/nyaruka/phonenumbers/v2"
	"github.com/nyaruka/phonenumbers/v2/timezone"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// windowStep and windowHorizon bound the search for the next calling window: a
// quarter hour is finer than any setting, and a week covers every weekday mask.
const (
	windowStep    = 15 * time.Minute
	windowHorizon = 8 * 24 * time.Hour
)

var _ phone.CallPolicySource = (*callStore)(nil)

// CallPolicy resolves how the workspace says this call works: whether it is
// inside calling hours in the callee's time zone now, and the voice, recording
// setting and company name the agent uses.
func (a *callStore) CallPolicy(ctx context.Context, taskID, toNumber string, now time.Time) (phone.CallPolicy, error) {
	orgID, mode, _, err := a.scope(ctx, taskID)
	if err != nil {
		return phone.CallPolicy{}, err
	}
	settings, err := a.store.GetPhoneSettings(ctx, orgID, mode)
	if err != nil {
		return phone.CallPolicy{}, err
	}
	org, err := a.store.GetOrganization(ctx, orgID)
	if err != nil {
		return phone.CallPolicy{}, fmt.Errorf("phonebind: read workspace %s: %w", orgID, err)
	}
	open, opensAt := CallingWindow(settings, NumberZones(toNumber), now)
	return phone.CallPolicy{
		Open: open, OpensAt: opensAt, VoiceID: settings.VoiceID,
		RecordCalls: settings.RecordCalls, Company: org.Name,
	}, nil
}

// NumberZones is every time zone a number could ring in. A geographic number
// maps to its area's zone; a number that maps to several (a US mobile with a
// wide prefix, a toll-free number) returns them all. An unparseable number or
// one with no known zone returns none.
func NumberZones(e164 string) []*time.Location {
	num, err := phonenumbers.Parse(e164, "US")
	if err != nil {
		return nil
	}
	names, err := timezone.GetTimeZonesForNumber(num)
	if err != nil {
		return nil
	}
	zones := make([]*time.Location, 0, len(names))
	for _, name := range names {
		if name == timezone.Unknown {
			continue
		}
		if loc, err := time.LoadLocation(name); err == nil {
			zones = append(zones, loc)
		}
	}
	return zones
}

// CallingWindow reports whether now is inside the calling hours in every zone
// the number could ring in, and if not, the next quarter hour when it is. A
// number in several zones is called only when it is a reasonable hour in all
// of them; a number with no known zone is not held back.
func CallingWindow(s storage.PhoneSettings, zones []*time.Location, now time.Time) (bool, time.Time) {
	if len(zones) == 0 {
		return true, time.Time{}
	}
	if openIn(s, zones, now) {
		return true, time.Time{}
	}
	t := now.Truncate(windowStep).Add(windowStep)
	for end := now.Add(windowHorizon); t.Before(end); t = t.Add(windowStep) {
		if openIn(s, zones, t) {
			return false, t
		}
	}
	return false, time.Time{}
}

func openIn(s storage.PhoneSettings, zones []*time.Location, t time.Time) bool {
	for _, loc := range zones {
		local := t.In(loc)
		if s.Weekdays&(1<<uint(local.Weekday())) == 0 {
			return false
		}
		minute := local.Hour()*60 + local.Minute()
		if minute < s.HoursStart || minute >= s.HoursEnd {
			return false
		}
	}
	return true
}
