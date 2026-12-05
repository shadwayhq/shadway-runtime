package emailbind

import "testing"

func TestPlatformLocalPartReadsAsTheWorkspace(t *testing.T) {
	cases := []struct {
		name, org, want string
	}{
		{"Brightline", "org_01K2GZ3A2B3C4D5E7K2M", "brightline-7k2m"},
		{"Acme Ops, Inc.", "org_ABCD", "acme-ops-inc-abcd"},
		{"!!!", "org_ABCD", "org_abcd"},
	}
	for _, tc := range cases {
		if got := platformLocalPart(tc.name, tc.org); got != tc.want {
			t.Errorf("platformLocalPart(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}
