package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/gateway"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/browserbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mandatecache"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// browserTaskGuard answers the browser runner's "may this run keep acting?"
// from the same trusted state the durable loop uses: the re-verified signed
// mandate plus the task's pause/cancel command. It keeps the browser child
// subordinate to the live mandate — a cancel or expiry stops the run before its
// next computer action, and an amended prohibition binds from that step's
// refreshed authority.
//
// Every check reads the task's authority head fresh (current config version,
// control state, spend) and only the immutable signed document at that version
// comes from the verified-mandate cache. A pause, cancel or amend is therefore
// seen on the very next check; what the cache saves is reloading and
// re-verifying a document this process has already verified.
type browserTaskGuard struct {
	store    *storage.Store
	mandates *mandatecache.Cache
	clock    shadway.Clock
}

var _ browserbind.TaskGuard = (*browserTaskGuard)(nil)

func newBrowserTaskGuard(store *storage.Store, verifier shadway.Signer, clock shadway.Clock) *browserTaskGuard {
	return &browserTaskGuard{store: store, mandates: mandatecache.New(verifier, 0), clock: clock}
}

// verified returns the verified mandate the head names.
func (g *browserTaskGuard) verified(ctx context.Context, head storage.TaskAuthorityHead) (shadway.Mandate, error) {
	key := mandatecache.Key{MandateID: head.MandateID, Version: head.ConfigVersion}
	return g.mandates.Verified(ctx, key, func(ctx context.Context) ([]byte, error) {
		return g.store.GetMandateConfigDocument(ctx, head.MandateID, head.ConfigVersion)
	})
}

// Check reports the task's live authority. A paused or canceled command, an
// expired mandate, or a mandate that no longer verifies all make the run
// non-runnable; cancellation and expiry are "revoked" (a hard stop), a pause is
// a soft one.
func (g *browserTaskGuard) Check(ctx context.Context, taskID string) (browserbind.TaskAuthority, error) {
	head, err := g.store.GetTaskAuthorityHead(ctx, taskID)
	if err != nil {
		return browserbind.TaskAuthority{}, err
	}
	if head.Status == "canceled" {
		return browserbind.TaskAuthority{Revoked: true}, nil
	}

	// A mandate is authority only while its signature verifies — the same
	// verify-on-read guarantee the durable loop enforces. A document that does
	// not decode or verify is no authority at all, so it revokes.
	m, err := g.verified(ctx, head)
	if errors.Is(err, mandatecache.ErrUnverified) {
		return browserbind.TaskAuthority{Revoked: true}, nil
	}
	if err != nil {
		return browserbind.TaskAuthority{}, err
	}
	if m.Expired(g.clock.Now().UTC()) {
		return browserbind.TaskAuthority{Revoked: true}, nil
	}
	if head.PauseRequested {
		// A pause is a soft stop: the run ends but not because authority was
		// revoked, so it settles canceled rather than mandate_revoked.
		return browserbind.TaskAuthority{Runnable: false}, nil
	}
	return browserbind.TaskAuthority{
		Runnable:  true,
		Version:   m.Version,
		MandateID: m.ID,
		Principal: m.Principal,
		// The cached mandate is shared; hand the runner its own copy.
		Prohibitions:  slices.Clone(m.Prohibitions),
		MaxSpendMinor: m.Limits.MaxSpendMinor,
	}, nil
}

// operationTaskGuard adapts the browser task guard to the operation runtime's
// TaskGuard. Both projections carry the same fields. This keeps one source of
// truth for "may this task keep acting?" across the legacy browser runner and the
// operation runner.
type operationTaskGuard struct{ inner *browserTaskGuard }

var _ operation.TaskGuard = operationTaskGuard{}

func (g operationTaskGuard) Check(ctx context.Context, taskID string) (operation.Authority, error) {
	a, err := g.inner.Check(ctx, taskID)
	if err != nil {
		return operation.Authority{}, err
	}
	return operation.Authority{
		Runnable: a.Runnable, Revoked: a.Revoked, Version: a.Version,
		Prohibitions: a.Prohibitions, MaxSpendMinor: a.MaxSpendMinor,
		MandateID: a.MandateID, Principal: a.Principal,
	}, nil
}

// operationMandateAuthorizer supplies the effect guard with the live, re-verified
// mandate for a task and the spend already committed and reserved under it. It reads
// from the same trusted state the browser guard uses, so a per-effect gate judges an
// effect against exactly the authority the mandate signs, with the true accumulated
// spend rather than a per-operation view.
type operationMandateAuthorizer struct{ inner *browserTaskGuard }

var _ operation.MandateAuthorizer = operationMandateAuthorizer{}

func (a operationMandateAuthorizer) Authorize(ctx context.Context, taskID string) (shadway.Mandate, gateway.State, error) {
	head, err := a.inner.store.GetTaskAuthorityHead(ctx, taskID)
	if err != nil {
		return shadway.Mandate{}, gateway.State{}, err
	}
	// A mandate is authority only while its signature verifies and it has not
	// expired. Either failure denies at the guard rather than judging against a
	// document that no longer binds. The returned mandate is the cache's shared
	// copy; the effect guard only reads it.
	m, err := a.inner.verified(ctx, head)
	if err != nil {
		return shadway.Mandate{}, gateway.State{}, fmt.Errorf("app: mandate no longer verifies: %w", err)
	}
	if m.Expired(a.inner.clock.Now().UTC()) {
		return shadway.Mandate{}, gateway.State{}, fmt.Errorf("app: mandate expired")
	}
	return m, gateway.State{SpentMinor: head.CommittedMinor + head.ReservedMinor}, nil
}
