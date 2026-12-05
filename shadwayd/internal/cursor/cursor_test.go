package cursor

import (
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	// A time with nanosecond detail, to prove nothing is lost across encode.
	want := time.Date(2026, 8, 13, 10, 30, 45, 123456789, time.UTC)
	enc := Encode(want, "ak_01ABC")

	got, id, err := Decode(enc)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !got.Equal(want) {
		t.Errorf("time = %v, want %v", got, want)
	}
	if id != "ak_01ABC" {
		t.Errorf("id = %q, want ak_01ABC", id)
	}
}

func TestDecodeRejectsGarbage(t *testing.T) {
	for _, bad := range []string{
		"",              // empty
		"not base64!!!", // not base64
		"aGVsbG8",       // base64 but no separator ("hello")
		"MTIzfA",        // "123|" — empty id
		"eHxhYg",        // "x|ab" — non-numeric timestamp
	} {
		if _, _, err := Decode(bad); err == nil {
			t.Errorf("Decode(%q) = nil error, want rejection", bad)
		}
	}
}
