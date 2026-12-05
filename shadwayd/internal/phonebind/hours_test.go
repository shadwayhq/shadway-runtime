package phonebind

import (
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// Calls go out 8 AM to 8 PM on weekdays in the callee's time, by default.
// Outside that window the next opening is the first quarter hour inside it, in
// every zone the number could ring in.
func TestCallingWindow(t *testing.T) {
	ny, la := mustZone(t, "America/New_York"), mustZone(t, "America/Los_Angeles")
	s := storage.DefaultPhoneSettings
	cases := []struct {
		name     string
		zones    []*time.Location
		now      time.Time
		wantOpen bool
		wantNext time.Time
	}{
		{name: "weekday morning", zones: []*time.Location{ny}, now: time.Date(2026, 10, 13, 10, 0, 0, 0, ny), wantOpen: true},
		{name: "before opening", zones: []*time.Location{ny}, now: time.Date(2026, 10, 13, 7, 50, 0, 0, ny),
			wantNext: time.Date(2026, 10, 13, 8, 0, 0, 0, ny)},
		{name: "closing time is closed", zones: []*time.Location{ny}, now: time.Date(2026, 10, 13, 20, 0, 0, 0, ny),
			wantNext: time.Date(2026, 10, 14, 8, 0, 0, 0, ny)},
		{name: "saturday waits for monday", zones: []*time.Location{ny}, now: time.Date(2026, 10, 17, 12, 0, 0, 0, ny),
			wantNext: time.Date(2026, 10, 19, 8, 0, 0, 0, ny)},
		{name: "every zone must be open", zones: []*time.Location{ny, la}, now: time.Date(2026, 10, 13, 9, 0, 0, 0, ny),
			wantNext: time.Date(2026, 10, 13, 8, 0, 0, 0, la)},
		{name: "unknown zone is not held back", now: time.Date(2026, 10, 17, 3, 0, 0, 0, time.UTC), wantOpen: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			open, next := CallingWindow(s, tc.zones, tc.now)
			if open != tc.wantOpen || !next.Equal(tc.wantNext) {
				t.Fatalf("open=%v next=%v, want open=%v next=%v", open, next, tc.wantOpen, tc.wantNext)
			}
		})
	}
}

// A geographic number maps to its area's zone.
func TestNumberZones(t *testing.T) {
	zones := NumberZones("+12125550142")
	if len(zones) != 1 || zones[0].String() != "America/New_York" {
		t.Fatalf("zones = %v, want New York", zones)
	}
	if zones := NumberZones("not a number"); len(zones) != 0 {
		t.Fatalf("zones = %v, want none", zones)
	}
}
