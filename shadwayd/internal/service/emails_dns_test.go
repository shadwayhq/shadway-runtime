package service

import (
	"context"
	"errors"
	"testing"
)

// TestCheckDomainReadsWhereReceiversLook holds the checks to where mail
// providers read the records for a Resend-sent subdomain: SPF on the send.
// return path, DMARC inherited from the parent domain.
func TestCheckDomainReadsWhereReceiversLook(t *testing.T) {
	dns := map[string][]string{
		"send.mail.shadway.com":              {"v=spf1 include:amazonses.com ~all"},
		"resend._domainkey.mail.shadway.com": {"p=MIGfMA0GCSqGSIb3DQEB"},
		"_dmarc.shadway.com":                 {"v=DMARC1; p=none"},
	}
	s := &Emails{lookupTXT: func(_ context.Context, name string) ([]string, error) {
		if r, ok := dns[name]; ok {
			return r, nil
		}
		return nil, errors.New("no such host")
	}}

	got := s.checkDomain(context.Background(), "mail.shadway.com")
	if !got.SPF || !got.DKIM || !got.DMARC {
		t.Fatalf("mail.shadway.com checks = %+v, want all three to pass", *got)
	}

	got = s.checkDomain(context.Background(), "acme.com")
	if got.SPF || got.DKIM || got.DMARC {
		t.Fatalf("acme.com checks = %+v, want none to pass", *got)
	}
}
