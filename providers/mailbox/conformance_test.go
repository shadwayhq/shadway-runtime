package mailbox_test

// The provider standard's acceptance test: providertest.RunProvider derives
// its assertions from the Descriptor itself — rejection fuzz from the
// declared vocabulary, replay proofs from the Idempotent flags, translator
// checks from the declared events — over the fake backend.

import (
	"context"
	"encoding/base64"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composiotest"
	"github.com/shadwayhq/shadway-runtime/providertest"
)

type conformanceStore struct {
	mu      sync.Mutex
	records map[string]mailbox.SendRecord
}

func (s *conformanceStore) GetSend(_ context.Context, key string) (mailbox.SendRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	if !ok {
		return mailbox.SendRecord{}, mailbox.ErrNotFound
	}
	return rec, nil
}

func (s *conformanceStore) ClaimSend(_ context.Context, rec mailbox.SendRecord) (mailbox.SendRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.records[rec.IdempotencyKey]; ok {
		return current, false, nil
	}
	s.records[rec.IdempotencyKey] = rec
	return rec, true, nil
}

func (s *conformanceStore) PutSend(_ context.Context, rec mailbox.SendRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.IdempotencyKey] = rec
	return nil
}

type conformanceClock struct{ now time.Time }

func (c conformanceClock) Now() time.Time { return c.now }

func TestConformance(t *testing.T) {
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	srv := composiotest.NewServer(
		"GMAIL_SEND_EMAIL", "GMAIL_REPLY_TO_THREAD",
		"OUTLOOK_SEND_EMAIL", "OUTLOOK_REPLY_EMAIL",
	)
	t.Cleanup(srv.Close)
	srv.Respond("GMAIL_SEND_EMAIL", map[string]any{"id": "m_send", "threadId": "t_send"})
	srv.Respond("GMAIL_REPLY_TO_THREAD", map[string]any{"id": "m_reply", "threadId": "t_known"})
	srv.Respond("GMAIL_FETCH_MESSAGE_BY_THREAD_ID", map[string]any{
		"messages": []any{map[string]any{
			"id": "m1", "threadId": "t_known", "sender": "supplier@x.com", "to": "me@x.com",
			"subject": "quote", "message_text": "3.80", "message_timestamp": "2026-08-12T09:00:00Z",
		}},
	})
	srv.Respond("OUTLOOK_GET_MESSAGE", map[string]any{
		"id": "m_o", "conversationId": "t_o", "sender": "supplier@x.com",
		"to_recipients": []any{"me@x.com"}, "subject": "re: quote",
		"body_preview": "3.95 works", "sent_date_time": "2026-08-12T09:45:00Z",
	})
	srv.Respond("GMAIL_FETCH_EMAILS", map[string]any{
		"messages": []any{map[string]any{
			"id": "m1", "threadId": "t_known", "sender": "supplier@x.com", "to": "me@x.com",
			"subject": "revised proposal", "message_text": "see attached", "message_timestamp": "2026-08-12T09:00:00Z",
			"attachments": []any{map[string]any{
				"attachment_id": "att_1", "filename": "proposal.pdf", "mime_type": "application/pdf", "size": float64(1024),
			}},
		}},
	})
	// A tiny valid PDF, base64url-encoded, so the fetched attachment ingests.
	srv.Respond("GMAIL_GET_ATTACHMENT", map[string]any{
		"filename": "proposal.pdf", "mime_type": "application/pdf",
		"data": base64.RawURLEncoding.EncodeToString([]byte("%PDF-1.4\n%%EOF\n")),
	})

	newDescriptor := func(t *testing.T) provider.Descriptor {
		p, err := mailbox.New(mailbox.Config{
			APIKey:        "sk_conformance",
			BaseURL:       srv.URL(),
			WebhookSecret: composiotest.WebhookSecret,
			Store:         &conformanceStore{records: make(map[string]mailbox.SendRecord)},
			Clock:         conformanceClock{now: now},
		})
		if err != nil {
			t.Fatal(err)
		}
		return p.Descriptor()
	}

	const ref = "gmail|usr_1|ca_1"
	providertest.RunProvider(t, providertest.Spec{
		New:        newDescriptor,
		Dispatches: srv.Dispatches,
		Now:        now,
		Executions: map[string]shadway.Execution{
			mailbox.ActionSend: {
				Action: shadway.Action{Name: mailbox.ActionSend, Params: map[string]any{
					"to":      []string{"supplier@x.com"},
					"subject": "quote request",
					"body":    "please quote 10k units",
				}},
				Credentials:    shadway.Credentials{Ref: ref},
				IdempotencyKey: "exec:t-conformance:0:0",
			},
			mailbox.ActionReply: {
				Action: shadway.Action{Name: mailbox.ActionReply, Params: map[string]any{
					"thread_id":       "t_known",
					"body":            "3.80 accepted",
					"to":              []string{"supplier@x.com"},
					"last_message_id": "m1",
				}},
				Credentials:    shadway.Credentials{Ref: ref},
				IdempotencyKey: "exec:t-conformance:1:0",
			},
			mailbox.ActionReadThread: {
				Action: shadway.Action{Name: mailbox.ActionReadThread, Params: map[string]any{
					"thread_id": "t_known",
				}},
				Credentials: shadway.Credentials{Ref: ref},
			},
			mailbox.ActionSearch: {
				Action: shadway.Action{Name: mailbox.ActionSearch, Params: map[string]any{
					"query": "from:supplier@x.com has:attachment",
				}},
				Credentials: shadway.Credentials{Ref: ref},
			},
			mailbox.ActionGetAttachment: {
				Action: shadway.Action{Name: mailbox.ActionGetAttachment, Params: map[string]any{
					"message_id":    "m1",
					"attachment_id": "att_1",
				}},
				Credentials: shadway.Credentials{Ref: ref},
			},
		},
		Deliveries: func(t *testing.T) []providertest.Delivery {
			gmailBody := []byte(`{"id":"msg_1","metadata":{"trigger_slug":"GMAIL_NEW_GMAIL_MESSAGE",` +
				`"connected_account_id":"ca_1","user_id":"usr_1"},` +
				`"data":{"message_id":"m_in","thread_id":"t_in","sender":"supplier@x.com",` +
				`"to":"me@x.com","subject":"re: quote","message_text":"3.80",` +
				`"message_timestamp":"2026-08-12T09:30:00Z"}}`)
			outlookBody := []byte(`{"id":"msg_2","metadata":{"trigger_slug":"OUTLOOK_MESSAGE_TRIGGER",` +
				`"connected_account_id":"ca_2","user_id":"usr_1"},"data":{"id":"m_o"}}`)
			return []providertest.Delivery{
				{Header: srv.SignDelivery("wh_conf_1", gmailBody, now), Body: gmailBody},
				{Header: srv.SignDelivery("wh_conf_2", outlookBody, now), Body: outlookBody},
			}
		},
	})
}
