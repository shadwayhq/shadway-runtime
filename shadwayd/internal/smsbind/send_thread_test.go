package smsbind

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeConversations struct {
	conv     storage.Conversation
	opened   []storage.OutboundOpen
	recorded []storage.OutboundMessage
	consent  string
}

func (f *fakeConversations) OpenOutboundConversation(_ context.Context, o storage.OutboundOpen) (storage.Conversation, error) {
	f.opened = append(f.opened, o)
	return f.conv, nil
}

func (f *fakeConversations) RecordOutboundMessage(_ context.Context, m storage.OutboundMessage) error {
	f.recorded = append(f.recorded, m)
	return nil
}

func (f *fakeConversations) SetConversationConsent(_ context.Context, _, consent string, _ time.Time) error {
	f.consent = consent
	return nil
}

func threadedSend(t *testing.T, outcome shadway.Result, conv storage.Conversation) (shadway.Result, *sendFixture, *fakeConversations) {
	t.Helper()
	fixture := &sendFixture{outcome: outcome}
	convs := &fakeConversations{conv: conv}
	sender := &durableSender{channel: fixture, store: fixture, conversations: convs}
	ex := shadway.Execution{
		IdempotencyKey: "exec:task:0:1", Credentials: shadway.Credentials{Ref: "+14155550199"},
		Action: shadway.Action{Name: sms.ActionSend, Params: map[string]any{"to": "(415) 555-2671", "body": "See you Tuesday"}},
	}
	result, err := sender.Execute(context.Background(), ex)
	if err != nil {
		t.Fatal(err)
	}
	return result, fixture, convs
}

func TestSendThreadsIntoConversation(t *testing.T) {
	accepted := shadway.Result{OK: true, Output: map[string]any{"message_id": "msg_1", "status": "queued", "segments": int64(1)}}
	result, fixture, convs := threadedSend(t, accepted, storage.Conversation{ID: "cnv_1", Consent: storage.ConsentUnknown})

	if fixture.calls != 1 {
		t.Fatalf("dispatched %d times, want 1", fixture.calls)
	}
	if len(convs.opened) != 1 || convs.opened[0].ContactAddress != "+14155552671" || convs.opened[0].WorkspaceAddress != "+14155550199" {
		t.Errorf("opened = %+v, want the canonical pair", convs.opened)
	}
	if result.Output["conversation_id"] != "cnv_1" {
		t.Errorf("receipt = %+v, want conversation_id", result.Output)
	}
	if len(convs.recorded) != 1 || convs.recorded[0].Body != "See you Tuesday" || convs.recorded[0].ProviderMessageID != "msg_1" {
		t.Errorf("recorded = %+v", convs.recorded)
	}
}

func TestSendRefusesOptedOutConversation(t *testing.T) {
	result, fixture, _ := threadedSend(t, shadway.Result{OK: true}, storage.Conversation{ID: "cnv_1", Consent: storage.ConsentOptedOut})
	if fixture.calls != 0 {
		t.Fatalf("dispatched to an opted-out recipient")
	}
	if result.Err != "sms_recipient_opted_out" || result.Indeterminate {
		t.Errorf("result = %+v, want a definitive opt-out refusal", result)
	}
}

func TestVendorOptOutRecordsConsent(t *testing.T) {
	_, _, convs := threadedSend(t, shadway.Result{Err: "sms_recipient_opted_out"}, storage.Conversation{ID: "cnv_1"})
	if convs.consent != storage.ConsentOptedOut {
		t.Errorf("consent = %q, want opted_out after the vendor's block", convs.consent)
	}
	if len(convs.recorded) != 0 {
		t.Errorf("recorded a message that was never sent: %+v", convs.recorded)
	}
}
