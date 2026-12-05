package billingplan

import "time"

// AddMonths returns the boundary n calendar months after anchor, in UTC.
// Every boundary is computed from the original anchor, so a January 31 start
// returns to March 31 after February rather than drifting to the 28th.
func AddMonths(anchor time.Time, n int) time.Time {
	anchor = anchor.UTC()
	month := anchor.Month() + time.Month(n)
	last := time.Date(anchor.Year(), month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return time.Date(anchor.Year(), month, min(anchor.Day(), last), anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), time.UTC)
}

// MonthsElapsed returns how many whole monthly periods anchored at anchor
// have started by now, counting the first: 1 at the anchor itself, 0 before.
func MonthsElapsed(anchor, now time.Time) int {
	if now.Before(anchor) {
		return 0
	}
	anchor, now = anchor.UTC(), now.UTC()
	n := (now.Year()-anchor.Year())*12 + int(now.Month()-anchor.Month())
	if AddMonths(anchor, n).After(now) {
		n--
	}
	return n + 1
}
