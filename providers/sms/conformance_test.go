package sms

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providertest"
)

type fakeClient struct {
	sends int
	byKey map[string]Message
}

func (f *fakeClient) Send(_ context.Context, _ shadway.Credentials, req SendRequest) (Message, error) {
	if message, ok := f.byKey[req.IdempotencyKey]; ok {
		return message, nil
	}
	f.sends++
	message := Message{ID: "message-1", Status: "queued", Type: "SMS", EvidenceRef: "sms://message/message-1", Parts: 1}
	f.byKey[req.IdempotencyKey] = message
	return message, nil
}

func TestSendRequiresProviderParts(t *testing.T) {
	cases := []struct {
		name  string
		parts int64
	}{
		{name: "missing"},
		{name: "negative", parts: -1},
		{name: "implausible", parts: 101},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{byKey: map[string]Message{"key": {ID: "message-1", Status: "queued", Type: "SMS", EvidenceRef: "sms://message/message-1", Parts: tc.parts}}}
			p, err := New(client)
			if err != nil {
				t.Fatal(err)
			}
			result, err := p.Execute(context.Background(), shadway.Execution{IdempotencyKey: "key", Action: shadway.Action{Name: ActionSend}})
			if err != nil || result.OK || !result.Indeterminate || result.Err != "sms_segments_unknown" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestSendRejectsNonSMSProviderReceipt(t *testing.T) {
	client := &fakeClient{byKey: map[string]Message{"key": {ID: "message-1", Status: "queued", Type: "MMS", EvidenceRef: "sms://message/message-1", Parts: 1}}}
	p, err := New(client)
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Execute(context.Background(), shadway.Execution{IdempotencyKey: "key", Action: shadway.Action{Name: ActionSend}})
	if err != nil || result.OK || !result.Indeterminate || result.Err != "sms_receipt_unsupported" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestSendRejectsModelAuthoredSender(t *testing.T) {
	client := &fakeClient{byKey: map[string]Message{}}
	p, err := New(client)
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Execute(context.Background(), shadway.Execution{IdempotencyKey: "key",
		Action: shadway.Action{Name: ActionSend, Params: map[string]any{"to": "+14155552671", "body": "hello", "from": "+14155550000"}}})
	if err != nil || result.OK || result.Indeterminate || result.Err != "sms_sender_not_permitted" || client.sends != 0 {
		t.Fatalf("result=%+v dispatches=%d err=%v", result, client.sends, err)
	}
}
func (*fakeClient) GetMessage(context.Context, shadway.Credentials, string) (Message, error) {
	return Message{ID: "message-1", Status: "delivered"}, nil
}

func TestConformance(t *testing.T) {
	client := &fakeClient{byKey: map[string]Message{}}
	newDescriptor := func(t *testing.T) provider.Descriptor {
		p, err := New(client)
		if err != nil {
			t.Fatal(err)
		}
		return p.Descriptor()
	}
	providertest.RunProvider(t, providertest.Spec{New: newDescriptor, Dispatches: func() int { return client.sends },
		Executions: map[string]shadway.Execution{
			ActionSend:       {Action: shadway.Action{Name: ActionSend, Params: map[string]any{"to": "+15555550100", "body": "hello"}}, IdempotencyKey: "sms-key"},
			ActionGetMessage: {Action: shadway.Action{Name: ActionGetMessage, Params: map[string]any{"message_id": "message-1"}}},
		},
	})
}
