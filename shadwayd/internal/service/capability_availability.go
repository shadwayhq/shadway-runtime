package service

import "context"

// CapabilityGrantChecker supplies deployment and entitlement facts that the
// catalog alone cannot establish. The serving composition root provides it.
type CapabilityGrantChecker interface {
	CheckCapabilityGrant(ctx context.Context, orgID, mode, name string) error
}

type CapabilityAvailabilityReason string

const (
	CapabilityProviderMissing   CapabilityAvailabilityReason = "provider_missing"
	CapabilityNotEnabled        CapabilityAvailabilityReason = "not_enabled"
	CapabilityCatalogMissing    CapabilityAvailabilityReason = "catalog_missing"
	CapabilityActionUnavailable CapabilityAvailabilityReason = "action_unavailable"
)

// CapabilityAvailabilityError identifies the cause without exposing provider
// credentials or inferring deployment or billing state from a missing row.
type CapabilityAvailabilityError struct {
	Name   string
	Reason CapabilityAvailabilityReason
}

func (e *CapabilityAvailabilityError) Error() string {
	return "service: capability " + e.Name + ": " + string(e.Reason)
}
