package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// TestReconcileProviderWebhookEndpointSerializes proves the singleton contract:
// the row is materialized once, decide sees the current row, a persisted update is
// written back, and a later decide that declines to persist leaves it unchanged.
func TestReconcileProviderWebhookEndpointSerializes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	// Unique per run: the endpoint table is a global singleton keyed by
	// (provider, account), so a fixed key would collide across runs.
	provider := "email-" + ids.New("prov")
	const acct = "platform"

	// A fresh reconcile sees an empty row and persists an endpoint.
	got, err := s.ReconcileProviderWebhookEndpoint(ctx, provider, acct,
		func(cur ProviderWebhookEndpoint) (WebhookEndpointUpdate, bool, error) {
			if cur.URL != "" {
				t.Fatalf("fresh endpoint url = %q, want empty", cur.URL)
			}
			return WebhookEndpointUpdate{
				URL:                   "https://api.example.com/ingress/email",
				ExternalRefCiphertext: []byte("sealed-id"), SecretCiphertext: []byte("sealed-secret"),
			}, true, nil
		})
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if got.URL != "https://api.example.com/ingress/email" || string(got.SecretCiphertext) != "sealed-secret" {
		t.Fatalf("persisted endpoint = %+v", got)
	}

	// A second reconcile that declines to persist observes the stored row and
	// leaves it untouched.
	again, err := s.ReconcileProviderWebhookEndpoint(ctx, provider, acct,
		func(cur ProviderWebhookEndpoint) (WebhookEndpointUpdate, bool, error) {
			if string(cur.ExternalRefCiphertext) != "sealed-id" {
				t.Fatalf("second reconcile did not see the sealed id: %+v", cur)
			}
			return WebhookEndpointUpdate{}, false, nil
		})
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if string(again.SecretCiphertext) != "sealed-secret" {
		t.Fatal("declining to persist should have left the secret unchanged")
	}

	read, err := s.GetProviderWebhookEndpoint(ctx, provider, acct)
	if err != nil || read.URL != got.URL {
		t.Fatalf("get = %+v err %v", read, err)
	}
	if _, err := s.GetProviderWebhookEndpoint(ctx, "email-absent-"+ids.New("prov"), acct); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent endpoint = %v, want ErrNotFound", err)
	}
}
