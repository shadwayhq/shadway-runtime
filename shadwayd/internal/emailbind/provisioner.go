package emailbind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/providers/email"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ResourceType and ProviderName name the managed resource and its internal
// provider, matching the entitlements catalog's ExecutionResourceType for the
// email add-on. The composition root registers the provisioner under them.
const (
	ResourceType = "email_sender"
	ProviderName = "email"
)

// provisionAttrs is the operator-supplied request shape for an email_sender. An
// empty CustomDomain provisions a platform sender on the shared domain; a
// CustomDomain provisions a customer domain (DNS records surfaced, verify-poll).
// DomainID adopts a Resend domain the operator already created.
type provisionAttrs struct {
	CustomDomain  string `json:"custom_domain,omitempty"`
	FromLocalPart string `json:"from_local_part,omitempty"`
	FromName      string `json:"from_name,omitempty"`
	DomainID      string `json:"domain_id,omitempty"`
}

// storedAttrs is the non-secret attribute set a settled email_sender carries.
// The sender address and domain status are operator-visible; the DNS records are
// the dashboard's "publish these, then verify" list while pending.
type storedAttrs struct {
	SenderKind   string            `json:"sender_kind"`
	FromAddress  string            `json:"from_address"`
	CustomDomain string            `json:"custom_domain,omitempty"`
	DomainStatus string            `json:"domain_status,omitempty"`
	DNSRecords   []email.DNSRecord `json:"dns_records,omitempty"`
}

// credentials is the sealed credential payload the resolver opens at execution:
// the packed sender identity plus an optional BYO Resend key (empty selects the
// platform key). It never carries the platform key itself.
type credentials struct {
	Ref    string `json:"ref"`
	Secret string `json:"secret"`
}

// Provisioner drives email_sender resources through the email provider. It is
// the only shadwayd code that imports providers/email's lifecycle surface, so the
// Resend SDK stays confined to this package.
type Provisioner struct {
	provider *email.Provider
	store    *storage.Store
}

var _ provisioning.Provisioner = (*Provisioner)(nil)

// Provision creates a platform or custom sender. A platform sender comes back
// active. A custom domain is claimed in email_domain_claims first (a
// cross-tenant collision is a hard failure), then created at Resend and returned
// pending with its DNS records and provisioning.ErrPending.
func (p *Provisioner) Provision(ctx context.Context, req provisioning.ProvisionRequest) (provisioning.Resource, error) {
	var attrs provisionAttrs
	if err := unmarshalAttrs(req.Attributes, &attrs); err != nil {
		return provisioning.Resource{}, err
	}
	local, name := attrs.FromLocalPart, attrs.FromName
	if local == "" {
		// A platform address reads as the workspace, not its id: its name,
		// then a short tail of the id so two workspaces with one name never
		// share an address on the shared domain.
		org, err := p.store.GetOrganization(ctx, req.OrgID)
		if err != nil {
			return provisioning.Resource{}, fmt.Errorf("provision email sender: %w", err)
		}
		local = platformLocalPart(org.Name, req.OrgID)
		if name == "" {
			name = org.Name
		}
	}

	spec := email.SenderSpec{FromLocalPart: local, FromName: name}
	if attrs.CustomDomain != "" {
		domain := normalizeDomain(attrs.CustomDomain)
		// Claim before any provider call so two tenants cannot both provision the
		// same domain in the shared managed account.
		if err := p.store.ClaimEmailDomain(ctx, domain, req.OrgID, req.Mode, req.ResourceID); err != nil {
			return provisioning.Resource{}, fmt.Errorf("provision email sender: %w", err)
		}
		spec.CustomDomain = domain
		spec.DomainID = attrs.DomainID
	}

	res, err := p.provider.ProvisionSender(ctx, spec)
	if err != nil && !errors.Is(err, email.ErrDomainPending) {
		return provisioning.Resource{}, fmt.Errorf("provision email sender: %w", err)
	}
	resource, buildErr := p.resourceFrom(res, attrs.CustomDomain)
	if buildErr != nil {
		return provisioning.Resource{}, buildErr
	}
	if errors.Is(err, email.ErrDomainPending) {
		return resource, fmt.Errorf("%s: %w", res.Detail, provisioning.ErrPending)
	}
	return resource, nil
}

// Repair re-checks a pending custom domain's verification. It never re-seals the
// credential (VerifySender does not reconstruct the sender identity), only
// refreshes the domain status in attributes; a still-pending domain returns
// provisioning.ErrPending.
func (p *Provisioner) Repair(ctx context.Context, h provisioning.Handle) (provisioning.Resource, error) {
	if h.ExternalRef == "" {
		// A platform sender has no domain to verify; it is already active.
		return provisioning.Resource{}, nil
	}
	res, err := p.provider.VerifySender(ctx, h.ExternalRef)
	if err != nil && !errors.Is(err, email.ErrDomainPending) {
		return provisioning.Resource{}, fmt.Errorf("repair email sender: %w", err)
	}
	// Merge the refreshed status into the existing attributes so the sender
	// address and custom domain survive the repair.
	var attrs storedAttrs
	_ = json.Unmarshal(h.Attributes, &attrs)
	attrs.DomainStatus = res.Status.String()
	attrs.DNSRecords = res.DNSRecords
	merged, mErr := json.Marshal(attrs)
	if mErr != nil {
		return provisioning.Resource{}, fmt.Errorf("repair email sender: marshal attributes: %w", mErr)
	}
	resource := provisioning.Resource{Attributes: merged}
	if errors.Is(err, email.ErrDomainPending) {
		return resource, fmt.Errorf("%s: %w", res.Detail, provisioning.ErrPending)
	}
	return resource, nil
}

// Suspend is record-only for a sender: there is nothing to disable at Resend, and
// the entitlement gate already blocks execution.
func (p *Provisioner) Suspend(_ context.Context, _ provisioning.Handle) error {
	return nil
}

// Release deletes the sender's domain and drops its ownership claim, freeing the
// domain to be claimed again. Both steps are idempotent.
func (p *Provisioner) Release(ctx context.Context, h provisioning.Handle) error {
	if err := p.provider.ReleaseSender(ctx, h.ExternalRef); err != nil {
		return fmt.Errorf("release email sender: %w", err)
	}
	if err := p.store.ReleaseEmailDomainClaim(ctx, h.ResourceID); err != nil {
		return fmt.Errorf("release email sender: %w", err)
	}
	return nil
}

// resourceFrom projects a provisioned sender into the provisioning.Resource the
// service seals: the domain id as the external ref, the sealed credential
// payload, and the operator-visible attributes.
func (p *Provisioner) resourceFrom(res email.SenderResource, customDomain string) (provisioning.Resource, error) {
	creds, err := json.Marshal(credentials{Ref: email.PackSender(res.Sender)})
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("provision email sender: marshal credentials: %w", err)
	}
	kind := "platform"
	if customDomain != "" {
		kind = "custom"
	}
	attrs, err := json.Marshal(storedAttrs{
		SenderKind: kind, FromAddress: res.Sender.FromAddress,
		CustomDomain: normalizeDomain(customDomain), DomainStatus: res.Status.String(),
		DNSRecords: res.DNSRecords,
	})
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("provision email sender: marshal attributes: %w", err)
	}
	return provisioning.Resource{
		ExternalRef: res.DomainID,
		Credentials: creds,
		Attributes:  attrs,
	}, nil
}

// unmarshalAttrs decodes request attributes, tolerating an empty payload.
func unmarshalAttrs(raw []byte, into any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("emailbind: parse resource attributes: %w", err)
	}
	return nil
}

// normalizeDomain canonicalizes a sending domain so a claim is stable across
// case and a trailing dot. Full IDNA/punycode folding is deferred; the beta's
// domains are ASCII.
func normalizeDomain(domain string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
}

// sanitizeLocalPart derives a platform sender's local part from an org id,
// keeping only characters valid in an address local part.
func sanitizeLocalPart(orgID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(orgID) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "agent"
	}
	return b.String()
}

// platformLocalPart is a workspace's address on the shared domain:
// "brightline-7k2m" for Brightline. A name with no usable letters falls back to the
// id alone.
func platformLocalPart(name, orgID string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case b.Len() > 0 && !dash:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 24 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	id := sanitizeLocalPart(orgID)
	if slug == "" {
		return id
	}
	tail := id
	if len(tail) > 4 {
		tail = tail[len(tail)-4:]
	}
	return slug + "-" + tail
}
