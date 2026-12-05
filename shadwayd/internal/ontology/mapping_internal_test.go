package ontology

import (
	"testing"
	"time"
)

func TestParseInterval(t *testing.T) {
	ok := map[string]time.Duration{
		"45s": 45 * time.Second,
		"30m": 30 * time.Minute,
		"1h":  time.Hour,
		"7d":  7 * 24 * time.Hour,
		"2w":  14 * 24 * time.Hour,
	}
	for in, want := range ok {
		got, err := parseInterval(in)
		if err != nil || got != want {
			t.Errorf("parseInterval(%q) = (%v, %v), want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "h", "10", "7y", "-1h", "1.5h", "0d", "d7"} {
		if _, err := parseInterval(bad); err == nil {
			t.Errorf("parseInterval(%q) accepted a malformed interval", bad)
		}
	}
}

func TestParseClock(t *testing.T) {
	ok := map[string]int{
		"00:00": 0,
		"09:30": 9*60 + 30,
		"23:59": 23*60 + 59,
		"24:00": 24 * 60,
	}
	for in, want := range ok {
		got, err := parseClock(in)
		if err != nil || got != want {
			t.Errorf("parseClock(%q) = (%d, %v), want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "9:30am", "25:00", "12:60", "12", "24:01", "-1:00"} {
		if _, err := parseClock(bad); err == nil {
			t.Errorf("parseClock(%q) accepted a malformed clock", bad)
		}
	}
}
