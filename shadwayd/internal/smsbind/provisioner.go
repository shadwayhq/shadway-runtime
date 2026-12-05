package smsbind

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
)

// ResourceType and ProviderName name the managed resource and its internal
// provider, matching the entitlements catalog's ExecutionResourceType for the
// sms add-on. The composition root registers the provisioner under them.
const (
	ResourceType = "sms_sender"
	ProviderName = "sms"
)

// provisionAttrs is the operator-supplied request shape for an sms_sender. An
// empty From creates an unbound resource; dispatch is refused until a tenant-
// bound sender is provisioned.
type provisionAttrs struct {
	From string `json:"from,omitempty"`
}

// storedAttrs is the non-secret attribute set a settled sms_sender carries.
type storedAttrs struct {
	From    string `json:"from,omitempty"`
	Routing string `json:"routing"`
}

// credentials is the sealed credential payload the resolver opens at execution:
// the from identity sends originate as; empty means dispatch is unavailable.
// The Telnyx API key is the deployment key held by the channel, never sealed
// per-resource.
type credentials struct {
	Ref string `json:"ref"`
}

// Provisioner drives sms_sender resources. A sender is pure routing state — no
// vendor object is created — so every operation settles locally and instantly.
type Provisioner struct{}

var _ provisioning.Provisioner = (*Provisioner)(nil)

// Provision records the sender's routing identity and seals it as the
// execution credential. It touches no vendor API, so it never returns pending.
func (p *Provisioner) Provision(_ context.Context, req provisioning.ProvisionRequest) (provisioning.Resource, error) {
	var attrs provisionAttrs
	if len(req.Attributes) > 0 {
		if err := json.Unmarshal(req.Attributes, &attrs); err != nil {
			return provisioning.Resource{}, fmt.Errorf("smsbind: parse resource attributes: %w", err)
		}
	}
	routing := "unbound"
	if attrs.From != "" {
		routing = "number"
	}
	creds, _ := json.Marshal(credentials{Ref: attrs.From})
	stored, _ := json.Marshal(storedAttrs{From: attrs.From, Routing: routing})
	return provisioning.Resource{Credentials: creds, Attributes: stored}, nil
}

// Repair has nothing to poll: a sender settles active at provision time.
func (p *Provisioner) Repair(_ context.Context, _ provisioning.Handle) (provisioning.Resource, error) {
	return provisioning.Resource{}, nil
}

// Suspend is record-only: the entitlement gate already blocks execution.
func (p *Provisioner) Suspend(_ context.Context, _ provisioning.Handle) error { return nil }

// Release is record-only: there is nothing at the vendor to let go of.
func (p *Provisioner) Release(_ context.Context, _ provisioning.Handle) error { return nil }
