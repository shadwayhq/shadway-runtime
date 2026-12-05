package shadway

import (
	"testing"
	"time"
)

// atClock builds a time on a known weekday (2026-08-10 is a Monday) at the given
// wall-clock hour:minute, so the cases read as "is HH:MM inside the window".
func atClock(hour, minute int) time.Time {
	return time.Date(2026, 8, 10, hour, minute, 0, 0, time.UTC)
}

func TestQuietHoursAllows(t *testing.T) {
	t.Parallel()
	businessHours := QuietHours{StartMinute: 9 * 60, EndMinute: 17 * 60, TimeZone: "UTC"} // [09:00, 17:00)
	overnight := QuietHours{StartMinute: 22 * 60, EndMinute: 6 * 60, TimeZone: "UTC"}     // wraps midnight
	weekdaysOnly := QuietHours{StartMinute: 9 * 60, EndMinute: 17 * 60, TimeZone: "UTC", Days: []time.Weekday{
		time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday,
	}}

	cases := []struct {
		name string
		q    QuietHours
		t    time.Time
		want bool
	}{
		{"inside business hours", businessHours, atClock(12, 0), true},
		{"at the open bound is inside", businessHours, atClock(9, 0), true},
		{"at the close bound is outside (half-open)", businessHours, atClock(17, 0), false},
		{"before open is outside", businessHours, atClock(8, 59), false},
		{"overnight window admits the small hours", overnight, atClock(2, 0), true},
		{"overnight window admits late night", overnight, atClock(23, 0), true},
		{"overnight window excludes midday", overnight, atClock(12, 0), false},
		{"restricted weekday admits a time inside the window", weekdaysOnly, atClock(12, 0), true},
		{"restricted weekday denies a time outside the window", weekdaysOnly, atClock(20, 0), false},
		{"unrestricted weekend is allowed within window hours", weekdaysOnly, atClock(12, 0).AddDate(0, 0, 5), true},
		{"unrestricted weekend is allowed outside window hours", weekdaysOnly, atClock(3, 0).AddDate(0, 0, 5), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.q.Allows(tc.t); got != tc.want {
				t.Errorf("Allows(%s) = %v, want %v", tc.t.Format("Mon 15:04"), got, tc.want)
			}
		})
	}
}

func TestQuietHoursUsesSignedTimeZone(t *testing.T) {
	t.Parallel()
	q := QuietHours{StartMinute: 9 * 60, EndMinute: 17 * 60, TimeZone: "America/New_York"}
	// 12:30 UTC is 08:30 EDT, regardless of the host process timezone.
	now := time.Date(2026, 8, 10, 12, 30, 0, 0, time.UTC)
	if q.Allows(now) {
		t.Fatal("08:30 America/New_York was admitted to a 09:00 window")
	}
	next, ok := q.NextAllowed(now)
	if !ok {
		t.Fatal("NextAllowed reported no opening")
	}
	want := time.Date(2026, 8, 10, 13, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("NextAllowed = %s, want %s", next, want)
	}
}

// TestQuietHoursWeekdaysAreWhenTheRestrictionApplies pins the meaning of Days:
// the listed weekdays are when the window RESTRICTS activity, and every other
// day is unrestricted. Reading it the other way — confining all activity to the
// listed days — is the "agent acted outside its permitted hours" audit finding,
// so the weekend cases are explicit. It also covers an overnight (wrapped)
// window, whose small hours belong to the day it opened.
func TestQuietHoursWeekdaysAreWhenTheRestrictionApplies(t *testing.T) {
	t.Parallel()
	// "Act only during weekday business hours; weekends are free."
	businessWeekdays := QuietHours{StartMinute: 9 * 60, EndMinute: 17 * 60, TimeZone: "UTC", Days: []time.Weekday{
		time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday,
	}}
	// "Act only outside business hours on weekdays; weekends are free." The allowed
	// window wraps midnight, so a weekday evening runs into the next morning.
	offHoursWeekdays := QuietHours{StartMinute: 18 * 60, EndMinute: 9 * 60, TimeZone: "UTC", Days: []time.Weekday{
		time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday,
	}}

	// 2026-08-10 is a Monday; +1 day is Tuesday, +5 is Saturday, +6 is Sunday.
	tuesday := func(h, m int) time.Time { return atClock(h, m).AddDate(0, 0, 1) }
	saturday := func(h, m int) time.Time { return atClock(h, m).AddDate(0, 0, 5) }
	sunday := func(h, m int) time.Time { return atClock(h, m).AddDate(0, 0, 6) }

	cases := []struct {
		name string
		q    QuietHours
		t    time.Time
		want bool
	}{
		{"weekday inside business hours is allowed", businessWeekdays, atClock(12, 0), true},
		{"weekday before business hours is denied", businessWeekdays, atClock(8, 0), false},
		{"weekday after business hours is denied", businessWeekdays, atClock(18, 0), false},
		{"Saturday is unrestricted during business hours", businessWeekdays, saturday(12, 0), true},
		{"Saturday is unrestricted at night", businessWeekdays, saturday(23, 0), true},
		{"Sunday is unrestricted", businessWeekdays, sunday(9, 30), true},

		{"weekday evening is inside the off-hours window", offHoursWeekdays, atClock(20, 0), true},
		{"weekday midday is outside the off-hours window", offHoursWeekdays, atClock(12, 0), false},
		{"Monday's window runs into Tuesday's small hours", offHoursWeekdays, tuesday(2, 0), true},
		{"Saturday is unrestricted even at midday", offHoursWeekdays, saturday(12, 0), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.q.Allows(tc.t); got != tc.want {
				t.Errorf("Allows(%s) = %v, want %v", tc.t.Format("Mon 15:04"), got, tc.want)
			}
		})
	}
}
