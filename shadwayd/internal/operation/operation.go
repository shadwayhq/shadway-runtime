// Package operation is the durable execution runtime beneath an Action. It
// generalizes the browser run loop (lease, fence, heartbeat, settle, live
// authority, runtime-owned bounds, async wake) into a capability-agnostic
// Operation that any provider drives through a Driver. Browser and phone are
// both drivers over the same storage and runner; fax, mail, and document
// drafting will follow without new runtime.
//
// A loop driver runs an observe-reason-act cycle the runner leases and fences.
// An event driver (added later) advances through provider webhooks and adaptive
// polls instead of a driven loop. Both realize their work as Effects, each
// individually claimed before dispatch, authorized, dispatched once, and
// reconciled rather than repeated.
package operation

import (
	"context"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Mode says how the runtime advances a driver's operations. A loop driver is
// leased and driven; an event driver is woken by ingest and polls.
type Mode int

const (
	// ModeLoop is a driven observe-reason-act loop, like the browser runner.
	ModeLoop Mode = iota + 1
	// ModeEvent advances through provider webhooks and adaptive reconciliation
	// polls, with no long-lived goroutine. Added in a later phase.
	ModeEvent
)

// Driver is the capability-agnostic core every operation driver implements.
// Kind names the operation this driver realizes (the same value as the placing
// action, for example "browser.run"). Mode selects how the runner advances it.
type Driver interface {
	Kind() string
	Mode() Mode
}

// LoopDriver is a ModeLoop driver. The runner leases one operation, builds a
// fenced Handle for it, and calls Drive on the driver registered for its kind.
// Drive runs the operation to a resting state (or to a parked wait) using only
// the Handle to mutate state, so every write is fenced and a lost lease surfaces
// as storage.ErrLeaseLost that Drive returns unchanged.
type LoopDriver interface {
	Driver
	Drive(ctx context.Context, h *Handle) error
}

// Authority is the live authority projection for one operation, refreshed before
// every effect. It mirrors the browser runner's TaskAuthority so a driver can
// stop the moment a mandate is canceled, paused, or amended mid-flight.
type Authority struct {
	// Runnable is false when the mandate no longer authorizes work. The driver
	// must settle rather than dispatch another effect.
	Runnable bool
	// Revoked distinguishes a hard stop (canceled or expired) from a soft one,
	// so the driver settles with the right error code.
	Revoked bool
	// Version identifies the authority the effect acted under, recorded for
	// audit.
	Version int
	// Prohibitions and MaxSpendMinor are the live constraints refreshed each
	// effect, so an amendment binds from the next effect.
	Prohibitions  []string
	MaxSpendMinor int64
	// MandateID and Principal scope and attribute protected disclosure
	// authorizations, from the freshly verified mandate.
	MandateID string
	Principal string
}

// TaskGuard answers whether a task's mandate still authorizes work and yields
// the current authority to act under. The app implements it over the re-verified
// signed mandate. It is the same port the browser runner used, lifted here so
// every driver refreshes authority the same way. A nil guard means the runner
// falls back to the operation's claim-time snapshot.
type TaskGuard interface {
	Check(ctx context.Context, taskID string) (Authority, error)
}

// EffectProposal is one interaction a driver proposes before it dispatches. In
// this phase browser steps carry no money and are pre-authorized by the loop's
// own checks (Authorized true). A later phase adds the deterministic guard that
// turns a proposal into an authorized, denied, or paused effect and sets
// AmountMinor for spend-bearing effects.
type EffectProposal struct {
	// Kind names the interaction ("click", "type", "commit").
	Kind string
	// Params is the redacted, secret-free argument record for the audit.
	Params []byte
	// Consequence is the assessed consequence record, when one exists.
	Consequence []byte
	// AmountMinor reserves mandate spend when positive. A reservation that would
	// exceed the mandate cap fails the claim, and the driver denies the effect.
	AmountMinor int64
	// Authorized claims the effect already cleared for dispatch, skipping the
	// claimed state. Browser steps in this phase set it; the guard sets it later.
	Authorized bool
	// Progress is an optional short summary to record on the operation at claim.
	Progress string

	// The fields below feed the deterministic Guard. They are the live argument
	// values (not the redacted audit record in Params) the guard assesses the
	// effect's consequence and authority from. A driver that pre-authorizes an
	// effect (Authorized true) leaves them zero.

	// Spec is the effect's capability spec: its effect class, execution mode, and
	// consequence floor. The guard assesses consequence against it.
	Spec shadway.ActionSpec
	// ActionParams is the effect's live argument map, from which the guard reads
	// the declared spend and the values consequence assessment inspects.
	ActionParams map[string]any
	// ParamLabels carries the security labels of the arguments, for the guard's
	// classification checks.
	ParamLabels map[string]shadway.SecurityLabel
	// Audience is the resolved external recipients an outbound effect reaches,
	// which raises its consequence floor.
	Audience []string
	// Reason is the driver's short justification for the effect, recorded on the
	// synthetic action the guard judges.
	Reason string
	// Basis is the supporting assertions the driver cites for the effect. In v1
	// drivers supply none, so a consequence that demands a basis pauses.
	Basis []BasisRef

	// GrantedBy names the parent action whose grant covers this effect when
	// the mandate has no rule for the effect itself (browser.run for a
	// browser step). Mandates authorize capabilities, not every step inside
	// them, so without it every consequential step would be denied as
	// unlisted. Prohibitions and explicit deny rules still win.
	GrantedBy string
	// AskFirst makes an effect covered only by GrantedBy wait for a human
	// decision rather than proceed: the driver's default policy for its
	// consequence class (payments, agreements, deletions, messages).
	AskFirst bool
	// NeedFields is the structured detail an approval need carries for the
	// person deciding (what, where, which element), as JSON.
	NeedFields []byte
	// Hold parks the operation on the approval without releasing the lease,
	// so the driver keeps its live resources and waits for the answer in
	// place (see Handle.AwaitEffectDecision).
	Hold bool
	// Rules describes the change for the workspace's rules: its app, kinds of
	// change, who it reaches and the event it books, as the driver knows them
	// from the app's manifest or its own classification. Nil leaves the guard
	// to derive what it can from Spec, Audience and AmountMinor.
	Rules *rules.Effect
}

// initialEffectStatus maps a proposal to the effect status it is claimed at.
func (p EffectProposal) initialEffectStatus() string {
	if p.Authorized {
		return storage.EffectAuthorized
	}
	return storage.EffectClaimed
}
