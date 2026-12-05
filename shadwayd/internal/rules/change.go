package rules

import (
	"strings"
	"time"
)

// Effect is what the driver proposing a change knows about it: the app, the
// kinds of change, the addresses it reaches, the calendars it writes to and
// when its event starts. The guard adds what the workspace knows (who is
// outside it, who Shadway contacted before, their time zones) to make Facts.
type Effect struct {
	App        string
	Activities []Activity
	// Addresses are the email addresses and phone numbers the change
	// reaches, as the app was given them.
	Addresses []string
	// AudienceUnknown is set when the change reaches people the driver cannot
	// name, such as a message sent through a website's form.
	AudienceUnknown bool
	// Calendars are the calendars the change writes to, as the app was given
	// them: an email address, or an app's own name such as "primary".
	Calendars []string
	// Start is when the event starts; nil when the change books nothing or
	// the start could not be read.
	Start *time.Time
}

// ActivitiesOf maps an app operation's effect type to the activities rules
// read. event says whether the operation writes a calendar event, which turns
// a create into a booking.
func ActivitiesOf(effectType string, event bool) []Activity {
	switch effectType {
	case "create":
		if event {
			return []Activity{Book}
		}
		return []Activity{Create}
	case "modify":
		if event {
			return []Activity{Reschedule}
		}
		return []Activity{Change}
	case "delete":
		if event {
			return []Activity{Cancel, Delete}
		}
		return []Activity{Delete}
	case "send":
		return []Activity{Message}
	case "commit_money":
		return []Activity{Pay}
	case "change_access":
		return []Activity{Share}
	case "agree":
		return []Activity{Agree}
	}
	return nil
}

// AddressesIn reads the addresses an app parameter holds: one address, a
// comma-separated list, a list of addresses, or a list of records carrying an
// email (an attendee, a permission's grantee).
func AddressesIn(v any) []string {
	var out []string
	switch v := v.(type) {
	case string:
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	case []string:
		for _, s := range v {
			out = append(out, AddressesIn(s)...)
		}
	case []any:
		for _, item := range v {
			out = append(out, AddressesIn(item)...)
		}
	case map[string]any:
		for _, key := range []string{"email", "emailAddress", "address", "email_address", "phone"} {
			if inner, ok := v[key]; ok {
				return AddressesIn(inner)
			}
		}
	}
	return out
}

// StartIn reads an event's start: an RFC 3339 time, or a wall-clock time in
// zone (an IANA name) when it carries no offset. It reports false when the
// value cannot be read as a moment.
func StartIn(v any, zone string) (time.Time, bool) {
	s, ok := v.(string)
	if !ok {
		if m, isMap := v.(map[string]any); isMap {
			s, _ = m["dateTime"].(string)
			if z, _ := m["timeZone"].(string); z != "" {
				zone = z
			}
		}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	loc, err := time.LoadLocation(zone)
	if zone == "" || err != nil {
		return time.Time{}, false
	}
	for _, layout := range []string{"2006-01-02T15:04:05.9999999", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
