package mailout

import (
	"context"
	"net/mail"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// spacing is the gap between two emails from one address. Mail providers
// read many emails leaving at once as bulk mail; a few seconds apart reads
// as a person working through a list.
const spacing = 4 * time.Second

// slot picks when an email leaves: after the hold, after the address's
// previous email, inside sending hours in the recipient's time zone, and on a
// day the address is still under its limit.
func (o *Outbox) slot(ctx context.Context, tm storage.TaskMandate, from string, to []string, s storage.EmailSettings, now time.Time) (time.Time, error) {
	at := now.Add(time.Duration(s.HoldSeconds) * time.Second)
	if from != "" {
		latest, err := o.store.LatestSendAt(ctx, tm.OrgID, tm.Mode, from)
		if err != nil {
			return time.Time{}, err
		}
		if next := latest.Add(spacing); next.After(at) {
			at = next
		}
	}
	zone, err := o.zoneFor(ctx, tm, to)
	if err != nil {
		return time.Time{}, err
	}
	at = withinHours(at, zone, s)
	if from == "" {
		return at, nil
	}
	// Each full day pushes the email to the next day's opening. A week of full
	// days means something else is wrong; the email then waits at the last
	// opening found rather than looping.
	for range 7 {
		day := dayOf(at, zone)
		n, err := o.store.CountSendsBetween(ctx, tm.OrgID, tm.Mode, from, day, day.AddDate(0, 0, 1))
		if err != nil {
			return time.Time{}, err
		}
		if n < s.DailyLimit {
			break
		}
		at = withinHours(day.AddDate(0, 0, 1), zone, s)
	}
	return at, nil
}

// zoneFor is the time zone sending hours are read in: the first recipient's,
// when their address says where they are, else the job owner's, else none.
// With no zone, hours do not hold the email.
func (o *Outbox) zoneFor(ctx context.Context, tm storage.TaskMandate, to []string) (*time.Location, error) {
	if len(to) > 0 {
		if z := domainZone(bareAddress(to[0])); z != nil {
			return z, nil
		}
	}
	if tm.CreatedBy == "" {
		return nil, nil
	}
	name, err := o.store.ActorTimeZone(ctx, tm.CreatedBy, tm.OrgID)
	if err != nil || name == "" {
		return nil, err
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, nil
	}
	return loc, nil
}

// withinHours moves t forward to the next moment inside the sending hours,
// or returns it unchanged when it already is or there is no zone.
func withinHours(t time.Time, zone *time.Location, s storage.EmailSettings) time.Time {
	if zone == nil {
		return t
	}
	local := t.In(zone)
	for range 8 {
		day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, zone)
		open := day.Add(time.Duration(s.HoursStart) * time.Minute)
		shut := day.Add(time.Duration(s.HoursEnd) * time.Minute)
		if s.Weekdays&(1<<int(local.Weekday())) != 0 {
			if local.Before(open) {
				return open
			}
			if local.Before(shut) {
				return local
			}
		}
		local = day.AddDate(0, 0, 1)
	}
	return t
}

// dayOf is the start of t's day in zone, or in UTC with none.
func dayOf(t time.Time, zone *time.Location) time.Time {
	if zone == nil {
		zone = time.UTC
	}
	l := t.In(zone)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, zone)
}

// bareAddress is the lower-cased address in "Name <addr>" or a bare one.
func bareAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if a, err := mail.ParseAddress(raw); err == nil {
		raw = a.Address
	}
	if !strings.Contains(raw, "@") {
		return ""
	}
	return strings.ToLower(raw)
}

// countryZones places country domains that sit in one time zone. A domain
// spanning several (.us, .ca, .ru) or a generic one (.com) places nobody.
var countryZones = map[string]string{
	"at": "Europe/Vienna", "be": "Europe/Brussels", "ch": "Europe/Zurich", "cz": "Europe/Prague",
	"de": "Europe/Berlin", "dk": "Europe/Copenhagen", "ee": "Europe/Tallinn", "es": "Europe/Madrid",
	"fi": "Europe/Helsinki", "fr": "Europe/Paris", "gr": "Europe/Athens", "hu": "Europe/Budapest",
	"ie": "Europe/Dublin", "it": "Europe/Rome", "lt": "Europe/Vilnius", "lv": "Europe/Riga",
	"nl": "Europe/Amsterdam", "no": "Europe/Oslo", "pl": "Europe/Warsaw", "pt": "Europe/Lisbon",
	"ro": "Europe/Bucharest", "se": "Europe/Stockholm", "uk": "Europe/London", "ua": "Europe/Kyiv",
	"ae": "Asia/Dubai", "il": "Asia/Jerusalem", "in": "Asia/Kolkata", "sg": "Asia/Singapore",
	"hk": "Asia/Hong_Kong", "jp": "Asia/Tokyo", "kr": "Asia/Seoul", "cn": "Asia/Shanghai",
	"tw": "Asia/Taipei", "ph": "Asia/Manila", "nz": "Pacific/Auckland", "za": "Africa/Johannesburg",
	"ng": "Africa/Lagos", "ke": "Africa/Nairobi", "ar": "America/Argentina/Buenos_Aires",
	"cl": "America/Santiago", "pe": "America/Lima",
}

func domainZone(addr string) *time.Location {
	i := strings.LastIndexByte(addr, '.')
	if i < 0 {
		return nil
	}
	name, ok := countryZones[addr[i+1:]]
	if !ok {
		return nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil
	}
	return loc
}
