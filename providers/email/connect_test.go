package email_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resendtest"
)

func newProvider(t *testing.T, srv *resendtest.Server) *email.Provider {
	t.Helper()
	p, err := email.New(email.Config{
		APIKey:         "re_test",
		BaseURL:        srv.URL(),
		PlatformDomain: "mail.shadway.com",
		Store:          newMemStore(),
		Clock:          memClock{now: testNow},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestProvisionPlatformSender proves a platform sender is instant and needs no
// DNS: an address on the shared domain, active immediately.
func TestProvisionPlatformSender(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p := newProvider(t, srv)

	res, err := p.ProvisionSender(context.Background(), email.SenderSpec{FromLocalPart: "acme", FromName: "Acme"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != email.SenderActive {
		t.Fatalf("status = %v, want active", res.Status)
	}
	if res.Sender.FromAddress != "acme@mail.shadway.com" {
		t.Fatalf("from = %q", res.Sender.FromAddress)
	}
}

// TestProvisionCustomDomainPendingThenVerified drives the full custom-domain
// lifecycle: create → pending with DNS records → verify (still pending) → flip
// the domain verified → verify → active.
func TestProvisionCustomDomainPendingThenVerified(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p := newProvider(t, srv)
	ctx := context.Background()

	res, err := p.ProvisionSender(ctx, email.SenderSpec{
		CustomDomain: "acme.com", FromLocalPart: "agent", FromName: "Agent",
	})
	if !errors.Is(err, email.ErrDomainPending) {
		t.Fatalf("err = %v, want ErrDomainPending", err)
	}
	if res.Status != email.SenderPending || len(res.DNSRecords) == 0 {
		t.Fatalf("res = %+v, want pending with DNS records", res)
	}
	domainID := res.DomainID

	// Still unverified: verify keeps it pending.
	if _, err := p.VerifySender(ctx, domainID); !errors.Is(err, email.ErrDomainPending) {
		t.Fatalf("verify before DNS = %v, want ErrDomainPending", err)
	}

	// The customer publishes DNS; Resend now reports verified.
	srv.SetDomain(resend.Domain{ID: domainID, Name: "acme.com", Status: resend.DomainVerified})
	verified, err := p.VerifySender(ctx, domainID)
	if err != nil {
		t.Fatalf("verify after DNS = %v, want nil", err)
	}
	if verified.Status != email.SenderActive {
		t.Fatalf("status = %v, want active", verified.Status)
	}
}

// TestReleaseSenderIsIdempotent proves release deletes the domain and a second
// release against an already-gone domain still reports success.
func TestReleaseSenderIsIdempotent(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p := newProvider(t, srv)
	ctx := context.Background()

	res, _ := p.ProvisionSender(ctx, email.SenderSpec{CustomDomain: "acme.com", FromLocalPart: "agent"})
	if err := p.ReleaseSender(ctx, res.DomainID); err != nil {
		t.Fatal(err)
	}
	if err := p.ReleaseSender(ctx, res.DomainID); err != nil {
		t.Fatalf("second release must be a no-op success: %v", err)
	}
	if ids := srv.DomainIDs(); len(ids) != 0 {
		t.Fatalf("domains remain after release: %v", ids)
	}
	// A platform sender has no domain to release.
	if err := p.ReleaseSender(ctx, ""); err != nil {
		t.Fatalf("releasing an empty domain must be a no-op: %v", err)
	}
}

// TestCreateIngressReturnsSigningSecret proves the webhook passthrough surfaces
// the secret Resend mints.
func TestCreateIngressReturnsSigningSecret(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p := newProvider(t, srv)

	ep, err := p.CreateIngress(context.Background(), "https://shadway.example/ingress/email", email.SubscribedEventTypes())
	if err != nil {
		t.Fatal(err)
	}
	if ep.ID == "" || ep.SigningSecret == "" {
		t.Fatalf("endpoint = %+v, want id and signing secret", ep)
	}
}
