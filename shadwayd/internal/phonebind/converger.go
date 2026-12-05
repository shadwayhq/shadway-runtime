package phonebind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Uniform per-capability status values, shared with every managed capability so
// the SDK and dashboard render one model.
const (
	StatusProvisioning   = "provisioning"
	StatusRequiresAction = "requires_action"
	StatusReady          = "ready"
	StatusUnavailable    = "unavailable"
	StatusFailed         = "failed"
)

// sweepBatch bounds how many rows one sweep pass advances per category.
const sweepBatch = 100

// PhoneDesired is an agent's desired phone capability configuration, decoded from
// the agent's capability_config. A nil *PhoneDesired means the agent no longer
// wants phone.
type PhoneDesired struct {
	Country  string `json:"country,omitempty"`
	AreaCode string `json:"area_code,omitempty"`
	// Resource attaches a specific existing number (its pn_ id) instead of drawing
	// from the pool.
	Resource string `json:"resource,omitempty"`
}

// Converger reconciles an agent's desired phone capability with the number pool.
// ConvergeAgent is the low-latency path called after an agent write; Sweep is the
// durable, level-triggered recovery loop that finishes in-flight work and ages
// out drains and quarantines regardless of whether ConvergeAgent ran.
type Converger struct {
	pool  *Pool
	store *storage.Store
	clock shadway.Clock
}

// ConvergeAgent drives one agent toward its desired phone state. maxNumbers is the
// tenant's number quota (0 = unmetered), resolved by the caller from entitlements.
func (c *Converger) ConvergeAgent(ctx context.Context, orgID, mode, agentID string, desired *PhoneDesired, maxNumbers int) error {
	current, err := c.store.GetPhoneNumberByAgent(ctx, agentID, orgID, mode)
	hasCurrent := err == nil
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}

	if desired == nil {
		// Capability removed: drain the assigned number so existing mandates keep it
		// until they end, then it quarantines and returns to the pool.
		if hasCurrent && current.AssignmentStatus == storage.PhoneAssigned {
			return c.pool.Drain(ctx, current)
		}
		return nil
	}

	if hasCurrent {
		// Already bound (assigned or still draining from a prior removal): satisfied.
		return nil
	}

	if desired.Resource != "" {
		return c.attachSpecific(ctx, orgID, mode, agentID, desired.Resource)
	}
	if desired.AreaCode == "" {
		// Every chat job runs as its own agent, so drawing a number per agent
		// bought one per job. An agent that asks for no particular number
		// calls from the workspace's default; only a workspace with none
		// gets one bought.
		if _, ok, err := c.usableDefault(ctx, orgID, mode); err != nil || ok {
			return err
		}
	}
	_, err = c.pool.Acquire(ctx, orgID, mode, agentID, provisionAttrs{
		Country: desired.Country, AreaCode: desired.AreaCode,
	}, maxNumbers)
	return err
}

// attachSpecific binds a specific pooled number to the agent. It refuses a number
// assigned to another agent — reallocation is two explicit updates (remove from
// the old agent, add to the new).
func (c *Converger) attachSpecific(ctx context.Context, orgID, mode, agentID, numberID string) error {
	pn, err := c.store.GetPhoneNumber(ctx, numberID, orgID, mode)
	if err != nil {
		return err
	}
	if pn.AssignmentStatus != storage.PhoneAvailable {
		return fmt.Errorf("%w: number %s is %s, not available to attach", ErrInUse, numberID, pn.AssignmentStatus)
	}
	moving, err := c.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: orgID, Mode: mode,
		From: storage.PhoneAvailable, To: storage.PhoneAssigning, DesiredAgentID: agentID,
	})
	if err != nil {
		return err
	}
	_, err = c.pool.bind(ctx, moving, agentID)
	return err
}

// Sweep is the durable recovery pass. It advances draining numbers whose pins
// have cleared, promotes expired quarantines back to the pool, and is safe to run
// repeatedly — every step is a guarded transition, so a double sweep is a no-op.
func (c *Converger) Sweep(ctx context.Context) error {
	draining, err := c.store.ListDrainingPhoneNumbers(ctx, sweepBatch)
	if err != nil {
		return err
	}
	for _, pn := range draining {
		if err := c.pool.Detach(ctx, pn); err != nil {
			return fmt.Errorf("sweep: detach %s: %w", pn.ID, err)
		}
	}
	expired, err := c.store.ListExpiredQuarantinePhoneNumbers(ctx, c.clock.Now().UTC(), sweepBatch)
	if err != nil {
		return err
	}
	for _, pn := range expired {
		if err := c.pool.PromoteQuarantined(ctx, pn); err != nil {
			return fmt.Errorf("sweep: promote %s: %w", pn.ID, err)
		}
	}
	return nil
}

// PhoneCapabilityStatus is the computed per-capability status for an agent view.
type PhoneCapabilityStatus struct {
	Status   string
	Number   string
	Resource string
	Detail   string
}

// CapabilityStatus computes an agent's phone capability status from the pool row,
// never from stored state. entitled reports whether the tenant holds the phone
// add-on; a number bound and verified is ready, an in-flight one is provisioning,
// and a hard error surfaces as failed.
func (c *Converger) CapabilityStatus(ctx context.Context, orgID, mode, agentID string, entitled bool) (PhoneCapabilityStatus, error) {
	if !entitled {
		return PhoneCapabilityStatus{Status: StatusUnavailable}, nil
	}
	pn, err := c.store.GetPhoneNumberByAgent(ctx, agentID, orgID, mode)
	if errors.Is(err, storage.ErrNotFound) {
		def, ok, err := c.usableDefault(ctx, orgID, mode)
		if err != nil {
			return PhoneCapabilityStatus{}, err
		}
		if ok {
			return PhoneCapabilityStatus{Status: StatusReady, Number: def.E164, Resource: def.ID}, nil
		}
		return PhoneCapabilityStatus{Status: StatusProvisioning, Detail: "assigning a number"}, nil
	}
	if err != nil {
		return PhoneCapabilityStatus{}, err
	}
	switch pn.AssignmentStatus {
	case storage.PhoneAssigned:
		return PhoneCapabilityStatus{Status: StatusReady, Number: pn.E164, Resource: pn.ID}, nil
	case storage.PhoneDraining:
		// The agent dropped the capability but a mandate still holds the number.
		return PhoneCapabilityStatus{Status: StatusReady, Number: pn.E164, Resource: pn.ID, Detail: "draining"}, nil
	default:
		detail := pn.LastError
		if detail == "" {
			detail = "assigning a number"
		}
		return PhoneCapabilityStatus{Status: StatusProvisioning, Resource: pn.ID, Detail: detail}, nil
	}
}

// usableDefault returns the workspace's default number when it can place
// calls: bound to an agent or waiting in the pool, not draining or released.
func (c *Converger) usableDefault(ctx context.Context, orgID, mode string) (storage.PhoneNumber, bool, error) {
	pn, err := c.store.GetDefaultPhoneNumber(ctx, orgID, mode)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.PhoneNumber{}, false, nil
	}
	if err != nil {
		return storage.PhoneNumber{}, false, err
	}
	switch pn.AssignmentStatus {
	case storage.PhoneAssigned, storage.PhoneAvailable:
		return pn, true, nil
	}
	return storage.PhoneNumber{}, false, nil
}

// marshalProvisionAttrs encodes provision attributes for the provisioning
// service's request.
func marshalProvisionAttrs(attrs provisionAttrs) ([]byte, error) {
	raw, err := json.Marshal(attrs)
	if err != nil {
		return nil, fmt.Errorf("phonebind: marshal provision attributes: %w", err)
	}
	return raw, nil
}
