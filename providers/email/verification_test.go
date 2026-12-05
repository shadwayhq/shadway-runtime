package email_test

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resendtest"
)

func TestOwnershipDeliveryUsesStableProviderIdentity(t *testing.T) {
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p, err := email.New(email.Config{APIKey: "test", BaseURL: srv.URL(), PlatformDomain: "sandbox.example.com", Store: newMemStore(), Clock: memClock{now: testNow}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for range 2 {
		if err := p.SendOwnershipLink(ctx, "owner@example.com", "https://dashboard.example.com/verify#code=proof", "verification-one"); err != nil {
			t.Fatal(err)
		}
	}
	if srv.Dispatches() != 1 {
		t.Fatalf("duplicate verification delivered: %d", srv.Dispatches())
	}
	if err := p.SendOwnershipLink(ctx, "other@example.com", "https://dashboard.example.com/verify#code=proof", "verification-one"); err == nil {
		t.Fatal("changed recipient accepted under same delivery identity")
	}
	if err := p.SendOwnershipLink(ctx, "owner@example.com", "http://dashboard.example.com/verify#code=proof", "verification-two"); err == nil {
		t.Fatal("insecure ownership link accepted")
	}
	if srv.Dispatches() != 1 {
		t.Fatal("invalid acquisition delivery reached provider")
	}
}
