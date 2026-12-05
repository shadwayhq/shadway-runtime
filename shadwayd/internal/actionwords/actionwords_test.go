package actionwords

import "testing"

func TestWords(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{name: "known phrase", got: Phrase("phone.call"), want: "Make phone calls"},
		{name: "read-back folds", got: Phrase("phone.get_call"), want: ""},
		{name: "custom humanized", got: Phrase("procurement.create_po"), want: "Procurement: create po"},
		{name: "in a sentence", got: InSentence("Approval needed to phone.call for x."), want: "Approval needed to make phone calls for x."},
		{name: "unknown id kept", got: InSentence("See acme.com now."), want: "See acme.com now."},
		{name: "known reason", got: Reason("requirements:message_unbacked_fact"), want: "The message states something Shadway couldn't find in the job."},
		{name: "unknown code", got: Reason("requirements:new_thing"), want: "Shadway wants you to check this first."},
		{name: "prose passes", got: Reason("Over the daily limit."), want: "Over the daily limit."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}
