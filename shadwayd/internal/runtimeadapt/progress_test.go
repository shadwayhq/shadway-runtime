package runtimeadapt

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulehold"
)

func TestDescribeProgress(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		action shadway.Action
		want   string
	}{
		{
			name:   "mailbox send names the recipient",
			action: shadway.Action{Name: "mailbox.send", Audience: []string{"alex@brightline.example"}},
			want:   "Sent an email to alex@brightline.example.",
		},
		{
			name:   "mailbox reply names the recipient",
			action: shadway.Action{Name: "mailbox.reply", Audience: []string{"alex@brightline.example"}},
			want:   "Replied to alex@brightline.example.",
		},
		{
			name:   "read is a read, no recipient",
			action: shadway.Action{Name: "mailbox.read_thread"},
			want:   "Read the conversation.",
		},
		{
			name:   "send with no resolved audience stays generic",
			action: shadway.Action{Name: "mailbox.send"},
			want:   "Sent an email.",
		},
		{
			name:   "many recipients are bounded",
			action: shadway.Action{Name: "mailbox.send", Audience: []string{"a@x.com", "b@x.com", "c@x.com", "d@x.com"}},
			want:   "Sent an email to a@x.com, b@x.com, c@x.com and others.",
		},
		{
			name:   "a browser action reads generically",
			action: shadway.Action{Name: "browser.run", Audience: []string{"https://example.com"}},
			want:   "Ran a browser task.",
		},
		{
			name:   "checking on a call says nothing",
			action: shadway.Action{Name: "phone.get_call", Effect: shadway.EffectRead},
			want:   "",
		},
		{
			name:   "an unknown action still gets an honest line",
			action: shadway.Action{Name: "widget.frobnicate"},
			want:   "Ran widget.frobnicate.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := describeProgress(tc.action, &shadway.Result{OK: true}); got != tc.want {
				t.Errorf("describeProgress() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDescribeProgressOfAPlacedCall shows a started call with the number as
// people read it, and a call a workspace rule held as waiting, not started.
func TestDescribeProgressOfAPlacedCall(t *testing.T) {
	t.Parallel()
	call := shadway.Action{Name: "phone.call", Audience: []string{"+13125550147"}}

	started := &shadway.Result{OK: true, Operation: &shadway.OperationPlacement{ID: "op_1", Kind: "phone.call"}}
	if got, want := describeProgress(call, started), "Started a call to (312) 555-0147."; got != want {
		t.Errorf("started call = %q, want %q", got, want)
	}

	waiting := "Calling (312) 555-0147 at 8:00 AM CDT, when the workspace's calling hours allow it."
	held := &shadway.Result{
		OK: true, Output: map[string]any{"waiting": waiting},
		Operation: &shadway.OperationPlacement{ID: "op_2", Kind: rulehold.Kind},
	}
	if got := describeProgress(call, held); got != waiting {
		t.Errorf("held call = %q, want %q", got, waiting)
	}
}
