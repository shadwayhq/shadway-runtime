package execution

import (
	"encoding/json"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func TestServiceConsumption(t *testing.T) {
	cases := []struct {
		name      string
		action    string
		result    shadway.Result
		wantMeter string
	}{
		{name: "accepted send", action: "email.send", result: shadway.Result{OK: true, Proof: "email://message/m1"}, wantMeter: "email_sent_count"},
		{name: "reply", action: "mailbox.reply", result: shadway.Result{OK: true, Proof: "mailbox://message/m1"}, wantMeter: "email_sent_count"},
		{name: "mailbox send", action: "mailbox.send", result: shadway.Result{OK: true, Proof: "mailbox://message/m1"}, wantMeter: "email_sent_count"},
		{name: "thread read", action: "mailbox.read_thread", result: shadway.Result{OK: true, Proof: "mailbox://thread/t1"}, wantMeter: "inbox_read_count"},
		{name: "search", action: "mailbox.search", result: shadway.Result{OK: true, Proof: "mailbox://search"}, wantMeter: "inbox_search_count"},
		{name: "attachment", action: "mailbox.get_attachment", result: shadway.Result{OK: true, Proof: "mailbox://message/m1/attachment/a1"}, wantMeter: "inbox_attachment_count"},
		{name: "delivery read", action: "email.get_delivery", result: shadway.Result{OK: true, Proof: "email://message/m1"}},
		{name: "denied", action: "email.send", result: shadway.Result{Err: "recipient_not_permitted"}},
		{name: "uncertain", action: "email.send", result: shadway.Result{OK: true, Indeterminate: true, Proof: "email://message/m1"}},
		{name: "missing evidence", action: "email.send", result: shadway.Result{OK: true}},
		{name: "missing message identity", action: "email.send", result: shadway.Result{OK: true, Proof: "email://message/"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := serviceConsumption(tc.action, tc.result)
			if tc.wantMeter == "" {
				if got != nil {
					t.Fatalf("invented consumption: %+v", got)
				}
				return
			}
			if got == nil || got.Meter != tc.wantMeter || got.Unit != "count" || got.Units != 1 || got.EvidenceRef != tc.result.Proof {
				t.Fatalf("consumption=%+v", got)
			}
		})
	}
}

func TestSMSConsumptionUsesProviderSegments(t *testing.T) {
	cases := []struct {
		name   string
		result shadway.Result
		want   int64
	}{
		{name: "initial response", result: shadway.Result{OK: true, Proof: "sms://message/m1", Output: map[string]any{"segments": int64(2)}}, want: 2},
		{name: "durable replay", result: shadway.Result{OK: true, Proof: "sms://message/m1", Output: map[string]any{"segments": float64(3)}}, want: 3},
		{name: "number-preserving replay", result: shadway.Result{OK: true, Proof: "sms://message/m1", Output: map[string]any{"segments": json.Number("4")}}, want: 4},
		{name: "missing count", result: shadway.Result{OK: true, Proof: "sms://message/m1"}},
		{name: "fractional count", result: shadway.Result{OK: true, Proof: "sms://message/m1", Output: map[string]any{"segments": 1.5}}},
		{name: "missing evidence", result: shadway.Result{OK: true, Output: map[string]any{"segments": int64(1)}}},
		{name: "uncertain", result: shadway.Result{Indeterminate: true, Proof: "sms://message/m1", Output: map[string]any{"segments": int64(1)}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := serviceConsumption("sms.send", tc.result)
			if tc.want == 0 {
				if got != nil {
					t.Fatalf("invented SMS consumption: %+v", got)
				}
				return
			}
			if got == nil || got.Meter != "sms_outbound_segments" || got.Unit != "segment" || got.Units != tc.want || got.EvidenceRef != tc.result.Proof {
				t.Fatalf("SMS consumption=%+v", got)
			}
		})
	}
}
