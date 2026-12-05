package mailbox_test

// The composition-root wiring recipe, kept compiling so it cannot rot. A real
// deployment differs only in the injected pieces: a Postgres-backed
// SendStore, the app's ingress router behind RouteEvent, and real secrets
// from config.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox"
)

// exampleStore stands in for the app's Postgres-backed SendStore. The app
// indexes the same table by thread_id so its ingress Correlator can answer
// "which task owns this conversation" from the records the channel writes.
type exampleStore struct {
	mu      sync.Mutex
	records map[string]mailbox.SendRecord
}

func (s *exampleStore) GetSend(_ context.Context, key string) (mailbox.SendRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	if !ok {
		return mailbox.SendRecord{}, mailbox.ErrNotFound
	}
	return rec, nil
}

func (s *exampleStore) ClaimSend(_ context.Context, rec mailbox.SendRecord) (mailbox.SendRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.records[rec.IdempotencyKey]; ok {
		return current, false, nil
	}
	s.records[rec.IdempotencyKey] = rec
	return rec, true, nil
}

func (s *exampleStore) PutSend(_ context.Context, rec mailbox.SendRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.IdempotencyKey] = rec
	return nil
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func Example() {
	// 1. Assemble the provider from deployment config.
	p, err := mailbox.New(mailbox.Config{
		APIKey:        "sk_from_config",
		WebhookSecret: "whsec_from_config",
		Store:         &exampleStore{records: make(map[string]mailbox.SendRecord)},
		Clock:         systemClock{},
	})
	if err != nil {
		panic(err)
	}

	// 2. Bind the execute half. One line carries the whole contract:
	// channel, vocabulary (proxy-enforced), reconciler, verification policy.
	registry := channel.NewRegistry()
	if err := provider.Bind(registry, p.Descriptor()); err != nil {
		panic(err)
	}

	// 3. The webhook edge: raw body FIRST (the signature covers the exact
	// bytes), translate, then hand the event to the app's ingress router
	// (ingress.Router.Route). 5xx on error so the vendor redelivers.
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
			http.Error(w, "verification or translation failed", http.StatusInternalServerError)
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

	// 4. Account onboarding (app flow): send the user to AuthURL, then enable
	// inbound events and issue task grants with the packed ref.
	//
	//	session, _ := p.BeginConnect(ctx, "usr_123", mailbox.ToolkitGmail)
	//	// ...user completes OAuth at session.AuthURL...
	//	acct := mailbox.Account{Toolkit: mailbox.ToolkitGmail, UserID: "usr_123", ConnectionID: session.ConnectionID}
	//	_ = p.EnableInbound(ctx, acct)
	//	grant := shadway.Grant{Capability: "mailbox", CredentialRef: mailbox.PackRef(acct)}
	_ = shadway.Grant{Capability: "mailbox", CredentialRef: mailbox.PackRef(mailbox.Account{
		Toolkit: mailbox.ToolkitGmail, UserID: "usr_123", ConnectionID: "ca_abc",
	})}

	fmt.Println("wired")
	// Output: wired
}
