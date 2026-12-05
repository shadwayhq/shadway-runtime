package shadway

import "testing"

func TestActionQuestion(t *testing.T) {
	cases := []struct {
		name   string
		action Action
		want   string
	}{
		{name: "call", action: Action{Name: "phone.call", Audience: []string{"+13125550147"}}, want: "Call (312) 555-0147?"},
		{name: "international call", action: Action{Name: "phone.call", Audience: []string{"+442071838750"}}, want: "Call +442071838750?"},
		{name: "email", action: Action{Name: "mailbox.send", Audience: []string{"priya@lumen.com"}}, want: "Email priya@lumen.com?"},
		{name: "two", action: Action{Name: "email.send", Audience: []string{"a@x.com", "b@x.com"}}, want: "Email a@x.com and b@x.com?"},
		{name: "many", action: Action{Name: "email.send", Audience: []string{"a@x.com", "b@x.com", "c@x.com"}}, want: "Email a@x.com and 2 others?"},
		{name: "no audience", action: Action{Name: "phone.call"}, want: ""},
		{name: "unworded", action: Action{Name: "browser.run", Audience: []string{"a@x.com"}}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ActionQuestion(tc.action); got != tc.want {
				t.Errorf("ActionQuestion() = %q, want %q", got, tc.want)
			}
		})
	}
}
