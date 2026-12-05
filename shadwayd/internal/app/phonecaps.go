package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// phoneCapabilities adapts the phone convergence loop to the agent service's
// managed-capability ports: it turns an agent's declared capabilities and config
// into phone convergence, and computes the phone capability's readiness for the
// agent view. It is the one place the agent path meets the phone binding, so the
// service stays free of any phone- or vendor-specific type.
type phoneCapabilities struct {
	converger *phonebind.Converger
	store     *storage.Store
	quota     int
	channels  *channel.Registry
}

var (
	_ service.AgentConverger         = (*phoneCapabilities)(nil)
	_ service.CapabilityStatusReader = (*phoneCapabilities)(nil)
)

const phoneCapability = "phone"

// isPhoneCapability reports whether a declared capability belongs to the phone
// family. Agents declare dotted actions ("phone.call"), the same names mandates
// are checked against — matching only the bare "phone" namespace would make an
// agent that can call forever fail to draw a number.
func isPhoneCapability(c string) bool {
	return c == phoneCapability || strings.HasPrefix(c, phoneCapability+".")
}

// ConvergeAgent reconciles the agent's phone capability. Possessing any phone.*
// capability (with or without a config entry) is the desire; its absence drains
// any assigned number. Convergence only provisions when the tenant is entitled —
// otherwise the capability simply reports unavailable.
func (a *phoneCapabilities) ConvergeAgent(ctx context.Context, orgID, mode, agentID string, capabilities []string, capabilityConfig []byte) error {
	if !slices.ContainsFunc(capabilities, isPhoneCapability) {
		return a.converger.ConvergeAgent(ctx, orgID, mode, agentID, nil, a.quota)
	}
	if !a.entitled(ctx, orgID, mode) {
		// Possessed but not paid for: leave the pool untouched; the status reads
		// unavailable. Draining here would fight a re-grant.
		return nil
	}
	desired := a.phoneDesired(capabilityConfig)
	return a.converger.ConvergeAgent(ctx, orgID, mode, agentID, &desired, a.quota)
}

// CapabilityStatuses checks catalog, provider, entitlement, and resource readiness.
// Phone additionally checks the agent-specific number assignment.
func (a *phoneCapabilities) CapabilityStatuses(ctx context.Context, orgID, mode, agentID string, capabilities []string) (map[string]service.CapabilityReadiness, error) {
	out := make(map[string]service.CapabilityReadiness, len(capabilities))
	for _, c := range capabilities {
		ready, err := a.readiness(ctx, orgID, mode, c)
		if err != nil {
			return nil, err
		}
		out[c] = ready
		if ready.Status != phonebind.StatusReady || !isPhoneCapability(c) {
			continue
		}
		if a.converger == nil {
			out[c] = service.CapabilityReadiness{Status: phonebind.StatusUnavailable, Detail: "Phone provider is not configured."}
			continue
		}
		st, err := a.converger.CapabilityStatus(ctx, orgID, mode, agentID, a.entitled(ctx, orgID, mode))
		if err != nil {
			return nil, err
		}
		out[c] = service.CapabilityReadiness{Status: st.Status, Number: st.Number, Resource: st.Resource, Detail: st.Detail}
	}
	return out, nil
}

// phoneDesired decodes the phone entry from the agent's capability_config. An
// absent entry (phone possessed with no config) yields the zero desired, meaning
// "provision with defaults".
func (a *phoneCapabilities) phoneDesired(capabilityConfig []byte) phonebind.PhoneDesired {
	var m map[string]phonebind.PhoneDesired
	_ = json.Unmarshal(capabilityConfig, &m)
	return m[phoneCapability]
}

// entitled reports whether the tenant holds an active phone add-on.
func (a *phoneCapabilities) entitled(ctx context.Context, orgID, mode string) bool {
	ent, err := a.store.GetEntitlement(ctx, orgID, mode, phoneCapability)
	return err == nil && ent.Status == storage.EntitlementActive
}

// newPhoneCapabilities always supplies readiness, even without a phone provider.
func newPhoneCapabilities(g *providerGraph, store *storage.Store) (service.AgentConverger, service.CapabilityStatusReader) {
	a := &phoneCapabilities{converger: g.Converger(), store: store, channels: g.channels, quota: entitlements.Addons[phoneCapability].ResourceQuota}
	if a.converger == nil {
		return nil, a
	}
	return a, a
}

func (a *phoneCapabilities) readiness(ctx context.Context, orgID, mode, name string) (service.CapabilityReadiness, error) {
	unavailable := func(detail string) (service.CapabilityReadiness, error) {
		return service.CapabilityReadiness{Status: phonebind.StatusUnavailable, Detail: detail}, nil
	}
	caps, err := service.ResolveCapabilityGrant(ctx, a.store, orgID, mode, name)
	var unknown *service.CapabilityUnknownError
	if errors.As(err, &unknown) {
		return unavailable("No registered executable action for this capability.")
	}
	if err != nil {
		return service.CapabilityReadiness{}, err
	}
	for _, c := range caps {
		if c.Status != "active" || c.ExecutionMode != "available" {
			return unavailable("Capability is not active and executable.")
		}
		family, _, _ := strings.Cut(c.Name, ".")
		if _, ok := a.channels.Lookup(family); !ok {
			return unavailable("Capability provider is not configured.")
		}
	}
	addon, managed := entitlements.AddonFor(name)
	if managed {
		ent, err := a.store.GetEntitlement(ctx, orgID, mode, addon.Name)
		if errors.Is(err, storage.ErrNotFound) || (err == nil && ent.Status != storage.EntitlementActive) {
			return unavailable("Capability entitlement is not active.")
		}
		if err != nil {
			return service.CapabilityReadiness{}, err
		}
		if addon.ExecutionResourceType != "" && addon.AssignmentScope != entitlements.ScopeAgent {
			resources, err := a.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{
				ResourceTypes: []string{addon.ExecutionResourceType}, Statuses: []string{storage.ResourceActive},
			}, 1, nil, nil)
			if err != nil {
				return service.CapabilityReadiness{}, err
			}
			if len(resources) == 0 {
				return unavailable("Capability has no active backing resource.")
			}
		}
	}
	return service.CapabilityReadiness{Status: phonebind.StatusReady}, nil
}
