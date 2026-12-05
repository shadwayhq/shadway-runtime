package threads

import (
	"slices"
	"testing"
)

func TestCapabilityList(t *testing.T) {
	got := capabilityList([]string{"browser.run", "browser.get_run", "sms.send", "phone.text", "procurement.create_po"})
	want := []string{"Use a web browser", "Send texts", "Procurement: create po"}
	if !slices.Equal(got, want) {
		t.Fatalf("capabilityList = %v, want %v", got, want)
	}
}
