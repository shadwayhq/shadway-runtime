// Package provider defines the uniform surface every provider module exports
// and the one call a composition root makes to consume it.
//
// A provider is the two halves of one capability, built to the standard in
// providers/README.md: an execute half (a [shadway.Channel] plus the declared
// [shadway.Vocabulary] the proxy validates proposals against) and an optional
// ingress half (a [Translator] from the vendor's webhooks into
// [ingress.RawEvent]s). A [Descriptor] carries both as data, so binding a
// provider is one line and cannot silently drop a piece of its contract —
// the historical failure mode of option-style wiring, where a root binds the
// channel and forgets the reconciler or the vocabulary that made it safe.
//
// The Descriptor is configuration, not behavior: it is consumed once at the
// composition root, which is why it is a struct with nilable fields rather
// than an interface a provider must implement method-by-method. Connect/auth
// lifecycle (linking a user's account, enabling inbound events) is
// deliberately absent — that is application onboarding flow, not runtime
// surface; the standard fixes conventional names for it instead.
package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/ingress"
)

// ErrIngressNotReady means a translator could not obtain what it needs to verify
// a delivery — its signing secret is not provisioned yet, or the source holding
// it failed transiently. Unlike a bad signature or malformed body, which no retry
// can fix, this is transient: the webhook edge should return a retryable 5xx and
// let the vendor redeliver once ingress is ready, rather than a permanent 4xx
// that would make the vendor give up. Translators wrap it; edges match with
// [errors.Is].
var ErrIngressNotReady = errors.New("provider: ingress is not ready")

// Translator is the ingress half of a provider: one raw webhook delivery in,
// one routable event out.
//
// Implementations MUST verify the delivery's authenticity (signature,
// timestamp tolerance) BEFORE parsing its content, and MUST emit a
// ProviderEventID that is stable across the vendor's redeliveries of the same
// event — that identifier is the router's dedupe key, and an unstable one
// turns at-least-once delivery into duplicate wakes.
//
// ok=false with a nil error means "authentic, but not an occurrence we
// route" (an unrecognized trigger, a housekeeping notification): the webhook
// edge acknowledges the delivery and drops it. An error means the delivery
// could not be judged (bad signature, malformed body, an upstream fetch
// failed): the edge signals the vendor to retry. now is injected by the edge
// from its clock; a translator never reads the wall clock itself.
type Translator interface {
	Translate(ctx context.Context, hdr http.Header, body []byte, now time.Time) (ev ingress.RawEvent, ok bool, err error)
}

// EventSpec documents one inbound event kind a provider emits — the ingress
// twin of [shadway.ActionSpec]. It is not validated at runtime (the
// translator is trusted code); it exists so the conformance harness can hold
// a translator to its declared contract, and so the control plane can render
// webhook-event schemas from the same data (Phase 7).
type EventSpec struct {
	// Kind is the event's name: "capability.past_tense" ("email.received",
	// "phone.call_ended").
	Kind string `json:"kind"`
	// Description is one sentence of what occurred.
	Description string `json:"description"`
	// CorrelationKeys names the identifiers the translator emits, in the same
	// decreasing-specificity order as [ingress.RawEvent].CorrelationKeys
	// (e.g. "thread_id", "message_id"). Names, not values — documentation of
	// what the app's correlation store must be able to answer for.
	CorrelationKeys []string `json:"correlation_keys"`
	// Payload documents the normalized payload contract, field by field.
	Payload []shadway.ParamSpec `json:"payload,omitempty"`
}

// Descriptor is what a provider module's New ultimately yields: everything a
// composition root needs to bind and route the provider, as plain data.
type Descriptor struct {
	// Name is the provider's stable adapter identity ("email", "browser"). It
	// becomes [ingress.RawEvent].Provider — the dedupe namespace — and the
	// value log fields carry. By the standard it equals the capability: the
	// vendor behind the adapter is an implementation detail that must never
	// leak into recorded identity, or swapping vendors would re-key dedupe
	// history.
	Name string

	// Capability is the action namespace the provider executes ("email").
	Capability string

	// Actions is the declared vocabulary. Required: a provider without one
	// cannot be shape-validated, and [Bind] refuses it.
	Actions shadway.Vocabulary

	// Channel is the execute half. Required.
	Channel shadway.Channel

	// Reconciler is the optional post-hoc checker for ambiguous outcomes (see
	// [shadway.Reconciler]). Providers whose effects can land invisibly
	// (a send that timed out) ship one.
	Reconciler shadway.Reconciler

	// Verification is when the reconciler runs beyond the ambiguous cases.
	// Anything but [shadway.VerifyNone] requires Reconciler.
	Verification shadway.VerificationPolicy

	// Translator is the optional ingress half.
	Translator Translator

	// Events declares every kind the Translator can emit. Required exactly
	// when Translator is set: an undocumented event contract cannot be
	// conformance-tested or rendered.
	Events []EventSpec
}

// Validate reports the first structural defect in the descriptor: a missing
// half, a vocabulary/capability mismatch, a verification promise with no
// reconciler to keep it, or an ingress half with an undocumented (or
// mis-namespaced) event contract. Composition roots call it through [Bind];
// the conformance harness calls it directly.
func (d Descriptor) Validate() error {
	if d.Name == "" {
		return errors.New("provider: descriptor name is required")
	}
	if d.Capability == "" {
		return errors.New("provider: capability is required")
	}
	if d.Name != d.Capability {
		return fmt.Errorf("provider: name %q must equal capability %q: recorded identity must not encode the vendor",
			d.Name, d.Capability)
	}
	if d.Channel == nil {
		return fmt.Errorf("provider: %q: channel is required", d.Name)
	}
	if d.Actions.Len() == 0 {
		return fmt.Errorf("provider: %q: an action vocabulary is required", d.Name)
	}
	if got := d.Actions.Capability(); got != d.Capability {
		return fmt.Errorf("provider: %q: vocabulary declares capability %q", d.Name, got)
	}
	if d.Verification != shadway.VerifyNone && d.Reconciler == nil {
		return fmt.Errorf("provider: %q: verification policy %s requires a reconciler", d.Name, d.Verification)
	}
	if d.Translator != nil && len(d.Events) == 0 {
		return fmt.Errorf("provider: %q: a translator requires declared events", d.Name)
	}
	if d.Translator == nil && len(d.Events) > 0 {
		return fmt.Errorf("provider: %q: events are declared but no translator emits them", d.Name)
	}
	seenEvents := make(map[string]struct{}, len(d.Events))
	for _, e := range d.Events {
		if e.Kind == "" {
			return fmt.Errorf("provider: %q: event with empty kind", d.Name)
		}
		if a := (shadway.Action{Name: e.Kind}); a.Capability() != d.Capability {
			return fmt.Errorf("provider: %q: event kind %q is outside capability %q", d.Name, e.Kind, d.Capability)
		}
		if _, duplicate := seenEvents[e.Kind]; duplicate {
			return fmt.Errorf("provider: %q: duplicate event kind %q", d.Name, e.Kind)
		}
		seenEvents[e.Kind] = struct{}{}
		// Reuse the vocabulary's spec validator rather than maintaining a
		// parallel, weaker definition for inbound payloads. The synthetic action
		// is validation-only; event names already share the same namespace shape.
		if _, err := shadway.NewVocabulary(shadway.ActionSpec{Name: e.Kind, Params: e.Payload}); err != nil {
			return fmt.Errorf("provider: %q: event kind %q has invalid payload: %w", d.Name, e.Kind, err)
		}
	}
	return nil
}

// Bind validates d and binds its execute half — channel, vocabulary,
// reconciler, and verification policy together — so a composition root cannot
// bind a provider while forgetting the pieces that make it safe. One line per
// provider:
//
//	if err := provider.Bind(registry, desc); err != nil { ... }
//
// The ingress half is not bound here: the webhook edge owns the HTTP surface
// and calls the [Translator] itself, handing its output to the app's router.
func Bind(reg *channel.Registry, d Descriptor) error {
	if reg == nil {
		return errors.New("provider: registry is required")
	}
	if err := d.Validate(); err != nil {
		return err
	}
	opts := []channel.BindOption{channel.WithActions(d.Actions)}
	if d.Reconciler != nil {
		opts = append(opts, channel.WithReconciler(d.Reconciler))
	}
	if d.Verification != shadway.VerifyNone {
		opts = append(opts, channel.WithVerification(d.Verification))
	}
	return reg.Bind(d.Capability, d.Channel, opts...)
}
