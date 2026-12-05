package service

import "testing"

func TestActionTitleAndGroupReadTheName(t *testing.T) {
	cases := []struct {
		name      string
		wantTitle string
		wantGroup string
	}{
		{name: "scheduling.book_interview", wantTitle: "Book interview", wantGroup: "Scheduling"},
		{name: "email_and_documents.send_follow_up", wantTitle: "Send follow up", wantGroup: "Email and documents"},
		{name: "legal.contracts.file_signed", wantTitle: "Contracts file signed", wantGroup: "Legal"},
		{name: "records", wantTitle: "Records", wantGroup: "Records"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ActionTitle(tc.name); got != tc.wantTitle {
				t.Errorf("ActionTitle(%q) = %q, want %q", tc.name, got, tc.wantTitle)
			}
			if got := ActionGroup(tc.name); got != tc.wantGroup {
				t.Errorf("ActionGroup(%q) = %q, want %q", tc.name, got, tc.wantGroup)
			}
		})
	}
}
