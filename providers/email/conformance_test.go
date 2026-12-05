package email_test

// The provider standard's acceptance test: providertest.RunProvider derives its
// assertions from the Descriptor itself — rejection fuzz from the declared
// vocabulary, replay proofs from the Idempotent flags, translator checks from
// the declared events — over the fake Resend backend.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resendtest"
	"github.com/shadwayhq/shadway-runtime/providertest"
)

type memStore struct {
	mu      sync.Mutex
	records map[string]email.SendRecord
}

func newMemStore() *memStore { return &memStore{records: make(map[string]email.SendRecord)} }

func (s *memStore) GetSend(_ context.Context, key string) (email.SendRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	if !ok {
		return email.SendRecord{}, email.ErrNotFound
	}
	return rec, nil
}

func (s *memStore) ClaimSend(_ context.Context, rec email.SendRecord) (email.SendRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.records[rec.IdempotencyKey]; ok {
		return current, false, nil
	}
	s.records[rec.IdempotencyKey] = rec
	return rec, true, nil
}

func (s *memStore) PutSend(_ context.Context, rec email.SendRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.IdempotencyKey] = rec
	return nil
}

func (s *memStore) GetSendByMessageID(_ context.Context, messageID string) (email.SendRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if rec.MessageID == messageID {
			return rec, nil
		}
	}
	return email.SendRecord{}, email.ErrNotFound
}

// seed inserts a completed send record directly (test setup for get_delivery).
func (s *memStore) seed(rec email.SendRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.IdempotencyKey] = rec
}

type memClock struct{ now time.Time }

func (c memClock) Now() time.Time { return c.now }

func TestConformance(t *testing.T) {
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)

	senderRef := email.PackSender(email.Sender{FromAddress: "agent@mail.example.com", FromName: "Agent"})

	// get_delivery reads a message the task already sent: seed both the store
	// (ownership) and the fake (the readable state).
	const seededID = "re_seed"
	srv.SeedEmail(seededID, "delivered", "<abc@mail.example.com>")

	newDescriptor := func(t *testing.T) provider.Descriptor {
		store := newMemStore()
		store.seed(email.SendRecord{
			IdempotencyKey: "exec:t-conformance:seed:0",
			TaskID:         "t-conformance",
			Ref:            senderRef,
			Status:         email.SendSent,
			MessageID:      seededID,
		})
		p, err := email.New(email.Config{
			APIKey:        "re_conformance",
			BaseURL:       srv.URL(),
			WebhookSecret: resendtest.WebhookSecret,
			Store:         store,
			Clock:         memClock{now: now},
		})
		if err != nil {
			t.Fatal(err)
		}
		return p.Descriptor()
	}

	providertest.RunProvider(t, providertest.Spec{
		New:        newDescriptor,
		Dispatches: srv.Dispatches,
		Now:        now,
		Executions: map[string]shadway.Execution{
			email.ActionSend: {
				Action: shadway.Action{Name: email.ActionSend, Params: map[string]any{
					"to":      []string{"buyer@example.com"},
					"subject": "quote request",
					"body":    "please quote 10k units",
				}},
				Credentials:    shadway.Credentials{Ref: senderRef},
				IdempotencyKey: "exec:t-conformance:0:0",
			},
			email.ActionGetDelivery: {
				Action: shadway.Action{Name: email.ActionGetDelivery, Params: map[string]any{
					"message_id": seededID,
				}},
				Credentials:    shadway.Credentials{Ref: senderRef},
				IdempotencyKey: "exec:t-conformance:1:0",
			},
		},
		Deliveries: func(t *testing.T) []providertest.Delivery {
			delivered := []byte(`{"type":"email.delivered","created_at":"2026-08-12T09:30:00Z",` +
				`"data":{"email_id":"re_1","message_id":"<xyz@mail.example.com>",` +
				`"to":["buyer@example.com"],"subject":"quote request","created_at":"2026-08-12T09:30:00Z"}}`)
			bounced := []byte(`{"type":"email.bounced","created_at":"2026-08-12T09:31:00Z",` +
				`"data":{"email_id":"re_2","message_id":"<zzz@mail.example.com>",` +
				`"to":["bad@example.com"],"subject":"quote request","created_at":"2026-08-12T09:31:00Z",` +
				`"bounce":{"message":"mailbox does not exist","type":"Permanent","subType":"NoEmail"}}}`)
			return []providertest.Delivery{
				{Header: srv.SignDelivery("evt_conf_1", delivered, now), Body: delivered},
				{Header: srv.SignDelivery("evt_conf_2", bounced, now), Body: bounced},
			}
		},
	})
}
