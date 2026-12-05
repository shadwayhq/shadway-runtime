package billingplan

import (
	"testing"
	"time"
)

func TestAddMonthsRetainsOriginalAnchor(t *testing.T) {
	cases := []struct {
		name   string
		anchor string
		months int
		want   string
	}{
		{name: "first month", anchor: "2026-01-31T12:34:56Z", months: 1, want: "2026-02-28T12:34:56Z"},
		{name: "after short month", anchor: "2026-01-31T12:34:56Z", months: 2, want: "2026-03-31T12:34:56Z"},
		{name: "leap year", anchor: "2024-01-31T12:34:56Z", months: 1, want: "2024-02-29T12:34:56Z"},
		{name: "year rollover", anchor: "2026-01-31T12:34:56Z", months: 12, want: "2027-01-31T12:34:56Z"},
		{name: "utc instant", anchor: "2026-02-01T01:34:56+13:00", months: 2, want: "2026-03-31T12:34:56Z"},
		{name: "fractional second", anchor: "2026-01-31T12:34:56.123456789Z", months: 1, want: "2026-02-28T12:34:56.123456789Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			anchor, err := time.Parse(time.RFC3339Nano, tc.anchor)
			if err != nil {
				t.Fatal(err)
			}
			if got := AddMonths(anchor, tc.months).Format(time.RFC3339Nano); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestMonthsElapsed(t *testing.T) {
	anchor := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		now  time.Time
		want int
	}{
		{name: "before", now: anchor.Add(-time.Second), want: 0},
		{name: "at anchor", now: anchor, want: 1},
		{name: "just before second period", now: time.Date(2026, 2, 28, 11, 59, 0, 0, time.UTC), want: 1},
		{name: "second period", now: time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC), want: 2},
		{name: "third period", now: time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC), want: 3},
	}
	for _, tc := range cases {
		if got := MonthsElapsed(anchor, tc.now); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}
