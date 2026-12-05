package classify

import (
	"testing"
	"time"
)

func TestParseEmail(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"ada@example.com", "ada@example.com", true},
		{"Ada Lovelace <Ada@Example.com>", "ada@example.com", true},
		{"mailto:ops@example.org?subject=hi", "ops@example.org", true},
		{"a@b", "", false},
		{"not an email", "", false},
		{"write to ada@example.com today", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := ParseEmail(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseEmail(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParsePhone(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"+15551234567", "+15551234567", true},
		{"+44 20 7946 0958", "+442079460958", true},
		{"(555) 123-4567", "+15551234567", true},
		{"1-555-123-4567", "+15551234567", true},
		{"tel:+33.1.23.45.67.89", "+33123456789", true},
		{"12345", "", false},
		{"+0123456789", "", false},
		{"020 7946 0958", "", false}, // no country code outside NANP: never guessed
		{"call 555 123 4567", "", false},
		{"ord_12345678", "", false},
	}
	for _, tc := range cases {
		got, ok := ParsePhone(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParsePhone(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseDestination(t *testing.T) {
	cases := []struct {
		in   string
		want Destination
		ok   bool
	}{
		{"https://pay.example.com/checkout", DestinationURL, true},
		{"www.example.com/a", DestinationURL, true},
		{"ftp://example.com", "", false},
		{"/relative/path", "", false},
		{"bob@example.com", DestinationEmail, true},
		{"+15551234567", DestinationPhone, true},
		{"thread_123", "", false},
		{"Please see https://example.com", "", false},
	}
	for _, tc := range cases {
		got, ok := ParseDestination(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseDestination(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseMoney(t *testing.T) {
	cases := []struct {
		in   string
		want Money
		ok   bool
	}{
		{"$1,234.56", Money{Currency: "USD", Minor: 123456}, true},
		{"USD 12", Money{Currency: "USD", Minor: 1200}, true},
		{"12.50 EUR", Money{Currency: "EUR", Minor: 1250}, true},
		{"€1.234,56", Money{Currency: "EUR", Minor: 123456}, true},
		{"¥5000", Money{Currency: "JPY", Minor: 5000}, true},
		{"5 US$", Money{Currency: "USD", Minor: 500}, true},
		{"1234.5", Money{Minor: 123450}, true},
		{"-$20", Money{}, false},
		{"$-20", Money{Currency: "USD", Minor: -2000}, true},
		{"1.2.3", Money{}, false},
		{"$5 or $6", Money{}, false},
		{"¥50.5", Money{}, false},
		{"12,34,567", Money{}, false},
		{"", Money{}, false},
	}
	for _, tc := range cases {
		got, ok := ParseMoney(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseMoney(%q) = %+v, %v; want %+v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseDate(t *testing.T) {
	day := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want time.Time
		ok   bool
	}{
		{"2026-09-30", day, true},
		{"September 30, 2026", day, true},
		{"30 Sep 2026", day, true},
		{"09/30/2026", day, true},
		{"2026-09-30T00:00:00Z", day, true},
		{"next Tuesday", time.Time{}, false},
	}
	for _, tc := range cases {
		got, ok := ParseDate(tc.in)
		if !got.Equal(tc.want) || ok != tc.ok {
			t.Errorf("ParseDate(%q) = %v, %v; want %v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
