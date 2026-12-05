package exa

import (
	"encoding/json"
	"testing"
)

func TestDollarsToNano(t *testing.T) {
	cases := []struct {
		name        string
		input       string
		want        int64
		wantUnknown bool
	}{
		{name: "whole", input: "2", want: 2_000_000_000},
		{name: "half cent", input: "0.005", want: 5_000_000},
		{name: "sub micro", input: "0.000000125", want: 125},
		{name: "nine decimals", input: "0.123456789", want: 123_456_789},
		{name: "scientific", input: "1.25e-7", want: 125},
		{name: "explicit zero", input: "0"},
		{name: "missing", wantUnknown: true},
		{name: "malformed", input: "abc", wantUnknown: true},
		{name: "fractional nano", input: "0.0000000009", wantUnknown: true},
		{name: "too precise", input: "0.1234567899", wantUnknown: true},
		{name: "negative", input: "-1", wantUnknown: true},
		{name: "overflow", input: "9223372037", wantUnknown: true},
		{name: "huge exponent", input: "1e999999999", wantUnknown: true},
		{name: "invalid JSON number", input: "1.", wantUnknown: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := dollarsToNano(json.Number(tc.input))
			if tc.wantUnknown {
				if got != nil {
					t.Fatalf("unknown cost became %d", *got)
				}
				return
			}
			if got == nil || *got != tc.want {
				t.Fatalf("cost=%v, want %d", got, tc.want)
			}
		})
	}
}
