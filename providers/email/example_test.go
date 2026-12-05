package email_test

// The composition-root wiring recipe, kept compiling so it cannot rot. A real
// deployment differs only in the injected pieces: a Postgres-backed SendStore,
// the app's ingress router behind RouteEvent, and real secrets from config.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/email"
)

// exampleStore stands in for the app's Postgres-backed SendStore. The app also
// indexes the same table by provider_message_id (for delivery-event ownership)
// and by rfc_message_id (for the cross-provider reply bridge).
type exampleStore struct {
	mu      sync.Mutex
	records map[string]email.SendRecord
}

func (s *exampleStore) GetSend(_ context.Context, key string) (email.SendRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	if !ok {
		return email.SendRecord{}, email.ErrNotFound
	}
	return rec, nil
}

func (s *exampleStore) ClaimSend(_ context.Context, rec email.SendRecord) (email.SendRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.records[rec.IdempotencyKey]; ok {
		return current, false, nil
	}
	s.records[rec.IdempotencyKey] = rec
	return rec, true, nil
}

func (s *exampleStore) PutSend(_ context.Context, rec email.SendRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.IdempotencyKey] = rec
	return nil
}

func (s *exampleStore) GetSendByMessageID(_ context.Context, messageID string) (email.SendRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if rec.MessageID == messageID {
			return rec, nil
		}
	}
	return email.SendRecord{}, email.ErrNotFound
}

type exampleClock struct{}

func (exampleClock) Now() time.Time { return time.Now() }

func Example() {
	// 1. Assemble the provider from deployment config.
	p, err := email.New(email.Config{
		APIKey:         "re_from_config",
		PlatformDomain: "mail.shadway.com",
		WebhookSecret:  "whsec_from_config",
		Store:          &exampleStore{records: make(map[string]email.SendRecord)},
		Clock:          exampleClock{},
	})
	if err != nil {
		panic(err)
	}

	// 2. Bind the execute half. One line carries the whole contract: channel,
	// vocabulary (proxy-enforced), reconciler, verification policy.
	registry := channel.NewRegistry()
	if err := provider.Bind(registry, p.Descriptor()); err != nil {
		panic(err)
	}

	// 3. The webhook edge: raw body FIRST (the signature covers the exact bytes),
	// translate, then hand the event to the app's ingress router. Verification
	// happens inside Translate; a bad signature is an error the edge answers 4xx.
	routeEvent := func(ctx context.Context, ev ingress.RawEvent) (ingress.Disposition, error) {
		return ingress.DispositionRouted, nil // the app's router.Route in production
	}
	_ = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read", http.StatusInternalServerError)
			return
		}
		ev, ok, err := p.Descriptor().Translator.Translate(r.Context(), r.Header, body, time.Now())
		if err != nil {
			http.Error(w, "verification or translation failed", http.StatusBadRequest)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusOK) // authentic but unrouted: ack and drop
			return
		}
		if _, err := routeEvent(r.Context(), ev); err != nil {
			http.Error(w, "routing failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	// 4. Sender onboarding (app/operator flow): provision a sender, surface any
	// DNS records for a custom domain, and issue task grants with the packed ref.
	//
	//	res, _ := p.ProvisionSender(ctx, email.SenderSpec{FromLocalPart: "acme"})
	//	grant := shadway.Grant{Capability: "email", CredentialRef: email.PackSender(res.Sender)}
	_ = email.PackSender(email.Sender{FromAddress: "acme@mail.shadway.com", FromName: "Acme"})

	fmt.Println("wired")
	// Output: wired
}
