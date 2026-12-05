package runtimeadapt

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
)

func TestContinuationDeriver(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		action   shadway.Action
		result   shadway.Result
		wantLen  int
		wantCorr string
	}{
		{
			name:     "a sent email opens a reply wait keyed on its thread",
			action:   shadway.Action{Name: "mailbox.send", Audience: []string{"alex@brightline.example"}},
			result:   shadway.Result{OK: true, Output: map[string]any{"thread_id": "t_9", "message_id": "m_1"}},
			wantLen:  1,
			wantCorr: "thread:t_9",
		},
		{
			name:     "a reply opens one too",
			action:   shadway.Action{Name: "mailbox.reply", Audience: []string{"alex@brightline.example"}},
			result:   shadway.Result{OK: true, Output: map[string]any{"thread_id": "t_9"}},
			wantLen:  1,
			wantCorr: "thread:t_9",
		},
		{
			name:    "a send with no thread receipt opens nothing",
			action:  shadway.Action{Name: "mailbox.send"},
			result:  shadway.Result{OK: true, Output: map[string]any{}},
			wantLen: 0,
		},
		{
			name:    "a read opens nothing",
			action:  shadway.Action{Name: "mailbox.read_thread"},
			result:  shadway.Result{OK: true, Output: map[string]any{"thread_id": "t_9"}},
			wantLen: 0,
		},
	}

	deriver := NewContinuationDeriver()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := deriver.Derive(tc.action, tc.result)
			if len(got) != tc.wantLen {
				t.Fatalf("Derive() len = %d, want %d", len(got), tc.wantLen)
			}
			if tc.wantLen == 0 {
				return
			}
			c := got[0]
			if c.Correlation != tc.wantCorr {
				t.Errorf("correlation = %q, want %q", c.Correlation, tc.wantCorr)
			}
			if c.Kind != agent.ContinuationExternalReply {
				t.Errorf("kind = %q, want external_reply", c.Kind)
			}
			if len(tc.action.Audience) > 0 && c.Recipient != tc.action.Audience[0] {
				t.Errorf("recipient = %q, want %q", c.Recipient, tc.action.Audience[0])
			}
		})
	}
}

func TestSMSSendOpensConversationWait(t *testing.T) {
	action := shadway.Action{Name: "sms.send", Audience: []string{"+14155552671"}}
	got := ContinuationDeriver{}.Derive(action, shadway.Result{OK: true, Output: map[string]any{
		"message_id": "msg_1", "conversation_id": "cnv_1",
	}})
	if len(got) != 1 {
		t.Fatalf("continuations = %+v, want one", got)
	}
	c := got[0]
	if c.Kind != agent.ContinuationExternalReply || c.Correlation != "conversation:cnv_1" ||
		c.OutboundMessageID != "msg_1" || c.Recipient != "+14155552671" {
		t.Errorf("continuation = %+v", c)
	}
	// A send outside any conversation (a non-US number) opens no wait:
	// nothing could route a reply to it.
	if got := (ContinuationDeriver{}).Derive(action, shadway.Result{OK: true, Output: map[string]any{"message_id": "m"}}); len(got) != 0 {
		t.Errorf("unthreaded send opened %+v", got)
	}
}
