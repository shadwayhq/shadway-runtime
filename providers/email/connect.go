package email

import (
	"context"
	"errors"
	"strings"

	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
)

// ErrDomainPending signals that a custom sending domain exists but its DNS is
// not yet verified. The shadwayd provisioner maps this onto its own
// keep-polling outcome (provisioning.ErrPending); the sender is not usable until
// [Provider.VerifySender] reports it active.
var ErrDomainPending = errors.New("email: sending domain not yet verified")

// SenderStatus is a provisioned sender's normalized health.
type SenderStatus int

const (
	// SenderPending is a custom domain awaiting DNS verification.
	SenderPending SenderStatus = iota + 1
	// SenderActive is a usable sender.
	SenderActive
	// SenderFailed is a domain whose verification will not complete without
	// operator action (records wrong, or removed after verifying).
	SenderFailed
)

// String renders the status for resource attributes and logs.
func (s SenderStatus) String() string {
	switch s {
	case SenderPending:
		return "pending"
	case SenderActive:
		return "active"
	case SenderFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// DNSRecord is one DNS entry a customer must publish to verify their sending
// domain — surfaced to the dashboard's "add these records, then Verify" step.
type DNSRecord struct {
	Record   string
	Name     string
	Type     string
	Value    string
	TTL      string
	Priority int
	Status   string
}

// SenderSpec describes a sender to provision. An empty CustomDomain provisions
// a platform sender on the deployment's shared domain — instant, no DNS. A
// CustomDomain provisions a customer domain: DNS records are surfaced and the
// sender stays pending until verified. DomainID adopts a Resend domain the
// caller already created (the only way to attach to an existing domain — there
// is deliberately no find-by-name, which would let one tenant seize another's).
type SenderSpec struct {
	CustomDomain  string
	FromLocalPart string
	FromName      string
	DomainID      string
}

// SenderResource is a provisioned sender: the packable identity, its health,
// and — while pending — the DNS records the customer must publish.
type SenderResource struct {
	Sender     Sender
	Status     SenderStatus
	DomainID   string
	DNSRecords []DNSRecord
	// Detail is a human reason for a pending or failed status ("publish the DNS
	// records, then verify"), for the resource's last_error.
	Detail string
}

// ProvisionSender creates (or adopts) a sender. A platform sender comes back
// active. A custom domain comes back pending with DNS records and
// [ErrDomainPending]; the caller settles the resource as provisioning and polls
// [Provider.VerifySender]. An error other than ErrDomainPending is a hard
// failure.
func (p *Provider) ProvisionSender(ctx context.Context, spec SenderSpec) (SenderResource, error) {
	local := strings.TrimSpace(spec.FromLocalPart)
	if local == "" {
		return SenderResource{}, errors.New("email: sender local part is required")
	}

	if spec.CustomDomain == "" {
		if p.platformDomain == "" {
			return SenderResource{}, errors.New("email: no platform domain configured for platform senders")
		}
		return SenderResource{
			Sender: Sender{
				FromAddress: local + "@" + p.platformDomain,
				FromName:    spec.FromName,
			},
			Status: SenderActive,
		}, nil
	}

	domain, err := p.resolveDomain(ctx, spec)
	if err != nil {
		return SenderResource{}, err
	}
	res := SenderResource{
		Sender: Sender{
			FromAddress: local + "@" + spec.CustomDomain,
			FromName:    spec.FromName,
			DomainID:    domain.ID,
		},
		Status:     senderStatusOf(domain.Status),
		DomainID:   domain.ID,
		DNSRecords: dnsRecords(domain.Records),
	}
	if res.Status != SenderActive {
		res.Detail = "publish the DNS records, then verify the domain (status: " + domain.Status + ")"
		return res, ErrDomainPending
	}
	return res, nil
}

// resolveDomain either adopts the caller's existing domain (by id) or creates a
// new one. Adoption never looks a domain up by name.
func (p *Provider) resolveDomain(ctx context.Context, spec SenderSpec) (resend.Domain, error) {
	if spec.DomainID != "" {
		return p.client.GetDomain(ctx, spec.DomainID)
	}
	return p.client.CreateDomain(ctx, spec.CustomDomain)
}

// VerifySender triggers a re-check of the domain's DNS and returns its refreshed
// state. A still-unverified domain comes back pending with [ErrDomainPending];
// an active one comes back ready to use.
func (p *Provider) VerifySender(ctx context.Context, domainID string) (SenderResource, error) {
	// Triggering verification is best-effort; the authoritative read is the GET
	// that follows. A verify call against an already-verified domain is a no-op.
	_ = p.client.VerifyDomain(ctx, domainID)
	domain, err := p.client.GetDomain(ctx, domainID)
	if err != nil {
		return SenderResource{}, err
	}
	res := SenderResource{
		Status:     senderStatusOf(domain.Status),
		DomainID:   domain.ID,
		DNSRecords: dnsRecords(domain.Records),
	}
	if res.Status != SenderActive {
		res.Detail = "domain not yet verified (status: " + domain.Status + ")"
		return res, ErrDomainPending
	}
	return res, nil
}

// ReleaseSender deletes the sender's domain. Idempotent: an already-deleted
// domain reports success. A platform sender has no domain to release ("").
func (p *Provider) ReleaseSender(ctx context.Context, domainID string) error {
	if domainID == "" {
		return nil
	}
	return p.client.DeleteDomain(ctx, domainID)
}

// IngressEndpoint is a registered webhook destination and the signing secret
// Resend minted for it. The shadwayd webhook singleton seals the secret and
// verifies deliveries with it.
type IngressEndpoint struct {
	ID            string
	URL           string
	Events        []string
	SigningSecret string
}

// SubscribedEventTypes is the Resend event set the platform endpoint registers
// for. It includes email.sent — dropped at the edge as unrouted, but its
// arrival is an RFC-ID enrichment opportunity — alongside the delivery outcomes
// the translator routes.
func SubscribedEventTypes() []string {
	return []string{
		"email.sent", "email.delivery_delayed",
		"email.delivered", "email.bounced", "email.complained",
		"email.failed", "email.suppressed",
		// A reply to a Shadway-address email, on a domain with receiving on.
		"email.received",
	}
}

// CreateIngress registers a webhook endpoint. The singleton-vs-reconcile logic
// lives in shadwayd; this is the thin vendor passthrough.
func (p *Provider) CreateIngress(ctx context.Context, url string, events []string) (IngressEndpoint, error) {
	ep, err := p.client.CreateWebhook(ctx, url, events)
	if err != nil {
		return IngressEndpoint{}, err
	}
	return ingressEndpoint(ep), nil
}

// ListIngress returns the registered webhook endpoints.
func (p *Provider) ListIngress(ctx context.Context) ([]IngressEndpoint, error) {
	eps, err := p.client.ListWebhooks(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]IngressEndpoint, 0, len(eps))
	for _, ep := range eps {
		out = append(out, ingressEndpoint(ep))
	}
	return out, nil
}

// UpdateIngress reconciles an endpoint's URL and event set.
func (p *Provider) UpdateIngress(ctx context.Context, id, url string, events []string) (IngressEndpoint, error) {
	ep, err := p.client.UpdateWebhook(ctx, id, url, events)
	if err != nil {
		return IngressEndpoint{}, err
	}
	return ingressEndpoint(ep), nil
}

func ingressEndpoint(ep resend.WebhookEndpoint) IngressEndpoint {
	return IngressEndpoint{ID: ep.ID, URL: ep.Endpoint, Events: ep.Events, SigningSecret: ep.SigningSecret}
}

// dnsRecords converts vendor records to the provider's public shape.
func dnsRecords(records []resend.DNSRecord) []DNSRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]DNSRecord, 0, len(records))
	for _, r := range records {
		out = append(out, DNSRecord{
			Record: r.Record, Name: r.Name, Type: r.Type, Value: r.Value,
			TTL: r.TTL, Priority: r.Priority, Status: r.Status,
		})
	}
	return out
}

// senderStatusOf maps Resend's domain status onto the normalized sender set. A
// temporary failure is a previously-verified domain Resend is re-checking, so
// it stays usable; only an outright verification failure is [SenderFailed].
func senderStatusOf(domainStatus string) SenderStatus {
	switch domainStatus {
	case resend.DomainVerified, resend.DomainPartiallyVerified, resend.DomainTemporaryFailure:
		return SenderActive
	case resend.DomainFailed, resend.DomainPartiallyFailed:
		return SenderFailed
	default: // not_started, pending, unknown
		return SenderPending
	}
}
