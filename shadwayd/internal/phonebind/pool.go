package phonebind

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Pool owns the number lifecycle operations the converger and the public
// resource endpoints call: acquire from the pool (or provision), bind to an
// agent, drain and detach on release, and permanently release. Every operation
// is crash-safe through the phone_numbers in-flight states — a stranded
// assigning/unassigning row is finished by the next convergence pass.
type Pool struct {
	provider          *phone.Provider
	store             *storage.Store
	provisioning      *provisioning.Service
	clock             shadway.Clock
	voiceAgentID      string
	voiceAgentVersion int
	quarantine        time.Duration
}

// ErrQuotaExceeded means the tenant already holds its maximum phone numbers, so a
// new one cannot be provisioned.
var ErrQuotaExceeded = errors.New("phonebind: phone number quota exceeded")

// Provision buys and imports a fresh number into the org pool, returning it
// available. The quota is checked first: a tenant at its ceiling is refused
// before any Telnyx spend. maxNumbers of 0 means unmetered.
func (p *Pool) Provision(ctx context.Context, orgID, mode string, attrs provisionAttrs, maxNumbers int) (storage.PhoneNumber, error) {
	if maxNumbers > 0 {
		count, err := p.store.CountActivePhoneNumbers(ctx, orgID, mode)
		if err != nil {
			return storage.PhoneNumber{}, err
		}
		if count >= int64(maxNumbers) {
			return storage.PhoneNumber{}, ErrQuotaExceeded
		}
	}
	raw, err := marshalProvisionAttrs(attrs)
	if err != nil {
		return storage.PhoneNumber{}, err
	}
	row, err := p.provisioning.Provision(ctx, orgID, mode, provisioning.ProvisionSpec{
		ResourceType:   ResourceType,
		IdempotencyKey: "phone:" + ids.New("prov"),
		Attributes:     raw,
	})
	if err != nil {
		return storage.PhoneNumber{}, fmt.Errorf("phonebind: provision number: %w", err)
	}
	return p.store.GetPhoneNumberByResource(ctx, row.ID)
}

// Acquire assigns a number to an agent: it draws an available one from the pool,
// or provisions a fresh one when the pool is empty, then binds it. It is the
// converger's path from "agent wants phone" to "number bound".
func (p *Pool) Acquire(ctx context.Context, orgID, mode, agentID string, attrs provisionAttrs, maxNumbers int) (storage.PhoneNumber, error) {
	pn, err := p.store.ClaimAvailablePhoneNumber(ctx, orgID, mode, agentID)
	switch {
	case err == nil:
		// Drew a pooled number, now in 'assigning' toward agentID.
	case errors.Is(err, storage.ErrPhonePoolEmpty):
		provisioned, provErr := p.Provision(ctx, orgID, mode, attrs, maxNumbers)
		if provErr != nil {
			return storage.PhoneNumber{}, provErr
		}
		// Move the freshly provisioned (available) row into assigning toward agentID.
		pn, err = p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
			ID: provisioned.ID, OrgID: orgID, Mode: mode,
			From: storage.PhoneAvailable, To: storage.PhoneAssigning, DesiredAgentID: agentID,
		})
		if err != nil {
			return storage.PhoneNumber{}, fmt.Errorf("phonebind: claim provisioned number: %w", err)
		}
	default:
		return storage.PhoneNumber{}, err
	}
	return p.bind(ctx, pn, agentID)
}

// bind binds the number to the agent at Retell, then verifies the binding before
// declaring it assigned — so a capability reports ready only when Retell actually
// holds the binding.
func (p *Pool) bind(ctx context.Context, pn storage.PhoneNumber, agentID string) (storage.PhoneNumber, error) {
	if err := p.provider.BindAgents(ctx, pn.E164, p.voiceAgentID, p.voiceAgentVersion); err != nil {
		return storage.PhoneNumber{}, fmt.Errorf("phonebind: bind agents: %w", err)
	}
	binding, err := p.provider.GetNumber(ctx, pn.E164)
	if err != nil {
		return storage.PhoneNumber{}, fmt.Errorf("phonebind: verify binding: %w", err)
	}
	if binding.OutboundAgent != p.voiceAgentID {
		return storage.PhoneNumber{}, fmt.Errorf("phonebind: binding verification failed for %s", pn.E164)
	}
	return p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: pn.OrgID, Mode: pn.Mode,
		From: storage.PhoneAssigning, To: storage.PhoneAssigned, AssignedAgentID: agentID,
	})
}

// Drain marks an assigned number for release: no new mandate may acquire it, but
// existing task pins keep using it until they clear. It is what capability
// removal triggers — never an immediate unbind.
func (p *Pool) Drain(ctx context.Context, pn storage.PhoneNumber) error {
	_, err := p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: pn.OrgID, Mode: pn.Mode,
		From: storage.PhoneAssigned, To: storage.PhoneDraining, AssignedAgentID: pn.AssignedAgentID,
	})
	return err
}

// Detach unbinds a draining number at Retell and quarantines it — but only once
// no active task still pins its resource. A number with live pins is left
// draining for the next sweep. The cooldown reflects that a number is a durable
// identity a callback can still reach.
func (p *Pool) Detach(ctx context.Context, pn storage.PhoneNumber) error {
	pins, err := p.store.CountActiveTaskPinsForResource(ctx, pn.ResourceID)
	if err != nil {
		return err
	}
	if pins > 0 {
		return nil // still in use by a running mandate; wait for the next sweep
	}
	moving, err := p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: pn.OrgID, Mode: pn.Mode,
		From: storage.PhoneDraining, To: storage.PhoneUnassigning,
	})
	if err != nil {
		return err
	}
	if err := p.provider.DetachAgents(ctx, moving.E164); err != nil {
		return fmt.Errorf("phonebind: detach agents: %w", err)
	}
	until := p.clock.Now().UTC().Add(p.quarantine)
	_, err = p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: pn.OrgID, Mode: pn.Mode,
		From: storage.PhoneUnassigning, To: storage.PhoneQuarantined, QuarantinedUntil: &until,
	})
	return err
}

// PromoteQuarantined returns a quarantined number whose cooldown has elapsed to
// the available pool.
func (p *Pool) PromoteQuarantined(ctx context.Context, pn storage.PhoneNumber) error {
	_, err := p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: pn.OrgID, Mode: pn.Mode,
		From: storage.PhoneQuarantined, To: storage.PhoneAvailable,
	})
	return err
}

// Release permanently returns a number to Telnyx. It refuses while the number is
// assigned, draining, or still pinned by an active task — a number in use must be
// detached first.
func (p *Pool) Release(ctx context.Context, orgID, mode, numberID string) (storage.PhoneNumber, error) {
	pn, err := p.store.GetPhoneNumber(ctx, numberID, orgID, mode)
	if err != nil {
		return storage.PhoneNumber{}, err
	}
	switch pn.AssignmentStatus {
	case storage.PhoneAvailable, storage.PhoneQuarantined:
		// releasable
	default:
		return storage.PhoneNumber{}, fmt.Errorf("%w: number %s is %s", ErrInUse, numberID, pn.AssignmentStatus)
	}
	pins, err := p.store.CountActiveTaskPinsForResource(ctx, pn.ResourceID)
	if err != nil {
		return storage.PhoneNumber{}, err
	}
	if pins > 0 {
		return storage.PhoneNumber{}, fmt.Errorf("%w: number %s is pinned by an active mandate", ErrInUse, numberID)
	}
	if _, err := p.provisioning.Release(ctx, pn.ResourceID, orgID, mode); err != nil {
		return storage.PhoneNumber{}, fmt.Errorf("phonebind: release number: %w", err)
	}
	return p.store.GetPhoneNumber(ctx, numberID, orgID, mode)
}

// ErrInUse marks a release refused because the number is still assigned or pinned.
var ErrInUse = errors.New("phonebind: phone number is in use")
