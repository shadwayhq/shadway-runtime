package resend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// Domain statuses as Resend reports them. The provider maps these onto its own
// normalized sender-status set; kept here as the raw vendor vocabulary.
const (
	DomainNotStarted        = "not_started"
	DomainPending           = "pending"
	DomainVerified          = "verified"
	DomainPartiallyVerified = "partially_verified"
	DomainPartiallyFailed   = "partially_failed"
	DomainFailed            = "failed"
	DomainTemporaryFailure  = "temporary_failure"
)

// DNSRecord is one DNS entry the customer must publish to verify a domain.
// Priority is present only on MX records (zero otherwise).
type DNSRecord struct {
	Record   string `json:"record"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Value    string `json:"value"`
	TTL      string `json:"ttl"`
	Priority int    `json:"priority,omitempty"`
	Status   string `json:"status"`
}

// Domain is a sending domain and the DNS records that verify it.
type Domain struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Status  string      `json:"status"`
	Records []DNSRecord `json:"records"`
}

// CreateDomain registers a sending domain and returns the DNS records the
// customer must publish. The domain starts unverified.
func (c *Client) CreateDomain(ctx context.Context, name string) (Domain, error) {
	var out Domain
	body := map[string]string{"name": name}
	if err := c.do(ctx, http.MethodPost, "/domains", c.apiKey, nil, body, &out); err != nil {
		return Domain{}, err
	}
	return out, nil
}

// GetDomain reads a domain's current verification state and records.
func (c *Client) GetDomain(ctx context.Context, domainID string) (Domain, error) {
	var out Domain
	if err := c.do(ctx, http.MethodGet, "/domains/"+url.PathEscape(domainID), c.apiKey, nil, nil, &out); err != nil {
		return Domain{}, err
	}
	return out, nil
}

// VerifyDomain triggers Resend to re-check the domain's DNS. The response
// carries only the id, so the caller reads [Client.GetDomain] afterward for the
// refreshed status. A no-op after the domain is already verified.
func (c *Client) VerifyDomain(ctx context.Context, domainID string) error {
	return c.do(ctx, http.MethodPost, "/domains/"+url.PathEscape(domainID)+"/verify", c.apiKey, nil, struct{}{}, nil)
}

// DeleteDomain removes a domain. A 404 is treated as success: the domain is
// already gone, the intended end state of a release.
func (c *Client) DeleteDomain(ctx context.Context, domainID string) error {
	err := c.do(ctx, http.MethodDelete, "/domains/"+url.PathEscape(domainID), c.apiKey, nil, nil, nil)
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
		return nil
	}
	return err
}
