package phonebind

import "testing"

// A number's place and type come from its digits.
func TestNumberPlaceAndType(t *testing.T) {
	city, state := numberPlace("+14155550142")
	if city == "" || state == "" {
		t.Fatalf("place = %q, %q", city, state)
	}
	t.Logf("+1 415 rings in %s, %s", city, state)
	if got := numberType("+18005550100"); got != "toll_free" {
		t.Fatalf("type = %s, want toll_free", got)
	}
	if got := numberType("+14155550142"); got != "local" {
		t.Fatalf("type = %s, want local", got)
	}
}
