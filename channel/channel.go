// Package channel routes an authorized action to the channel bound to its
// capability, and is the single point at which credentials are attached.
//
// It enforces the credential boundary that the rest of Shadway depends on:
// the model proposes an [shadway.Action] but never holds a credential, and a
// credential is resolved and handed to a channel ONLY for an action the gateway
// allowed. Two collaborators make that true:
//
//   - [Registry] binds a capability namespace ("browser", "email", "phone") to
//     the concrete [shadway.Channel] that executes it. The application binds its
//     channels at startup; the SDK routes to them by the action's capability
//     (see [shadway.Action.Capability]) and knows nothing about any specific one.
//
//   - [Proxy] is the executor. Given an action, the gateway's [shadway.Decision]
//     for it, its capability, and a credential reference, it refuses unless the
//     decision is Allow, resolves the reference into a credential through the
//     injected [Resolver], and hands the credential to the channel. The
//     credential exists only for the duration of that one call.
//
// The reference the caller passes comes from the task's [shadway.Grant] for the
// capability — an opaque handle chosen at issuance, never by the model — so a
// compromised or hallucinating model cannot name a credential it should not
// have, and cannot see the secret behind any handle.
package channel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// Sentinel errors, for callers that need to branch on failure mode with
// errors.Is.
var (
	// ErrDuplicateBinding is returned by Registry.Bind when a capability is
	// already bound. Re-binding is rejected rather than silently replacing a
	// channel that may already be executing work.
	ErrDuplicateBinding = errors.New("channel: capability already bound")

	// ErrNotBound is returned when a request names a capability no channel was
	// bound for.
	ErrNotBound = errors.New("channel: capability not bound")

	// ErrNotAllowed is returned when a request carries a decision whose verdict is
	// not Allow. It is the credential interlock: no credential is resolved and no
	// channel is invoked.
	ErrNotAllowed = errors.New("channel: action was not allowed by the gateway")
)

// Resolver is the credential vault boundary. It turns an opaque reference into a
// concrete [shadway.Credentials]. The application implements it against its
// secret store; the SDK never persists secret material itself.
//
// A resolver may return a credential that carries an inline secret (for a
// channel that needs the raw value) or one that carries only a downstream handle
// in its Ref (for a channel whose vendor holds the credential itself). The
// [Proxy] treats both identically: it resolves only against an Allow decision
// and hands the result to the channel for one call.
type Resolver interface {
	// Resolve returns the credential for ref. It MUST NOT log the returned secret,
	// and callers MUST NOT retain it beyond the execution it is resolved for.
	Resolve(ctx context.Context, ref string) (shadway.Credentials, error)
}

// EphemeralInputResolver is the one-shot secret boundary used after a human
// approves an action. Resolve returns the values without deleting them so a
// process crash before or during an idempotent provider call remains recoverable.
// Implementations must encrypt them at rest, enforce expiry, and bind references
// to their tenant and purpose. The durable caller deletes the encrypted source
// only after the execution step is checkpointed.
type EphemeralInputResolver interface {
	ResolveEphemeral(ctx context.Context, ref string) (map[string]string, error)
}

// Stable rejection codes the proxy writes to [shadway.Result].Err when a
// proposal fails its binding's declared vocabulary. They are recorded results,
// not Go errors — like no_grant, a shape rejection is an auditable outcome the
// planner reads on its next wake and corrects, not a crashed run. Together
// with the [shadway.ViolationCode] detail codes they form a closed set the
// control plane can enumerate.
const (
	// ErrCodeUnknownAction: the action name is not in the bound vocabulary.
	ErrCodeUnknownAction = "unknown_action"
	// ErrCodeInvalidParams: the action is declared but one or more params
	// violate their spec; Result.Output carries the violations.
	ErrCodeInvalidParams = "invalid_params"
)

// binding is one capability's full execution contract: the channel that acts,
// the declared action vocabulary the proxy validates against (when present),
// and (optionally) the reconciler that checks plus the policy for when
// checking happens.
type binding struct {
	ch         shadway.Channel
	reconciler shadway.Reconciler
	policy     shadway.VerificationPolicy
	vocab      shadway.Vocabulary
	hasVocab   bool
}

// Registry is a concurrency-safe capability-to-binding map. Bindings are
// typically made once at startup and looked up many times at runtime, so
// lookups take a read lock and do not contend.
type Registry struct {
	mu           sync.RWMutex
	byCapability map[string]binding
	// fallback, when set, executes actions in any namespace no static
	// binding claims (see BindFallback).
	fallback *binding
}

// NewRegistry returns an empty registry ready for use.
func NewRegistry() *Registry {
	return &Registry{byCapability: make(map[string]binding)}
}

// BindOption configures one capability binding beyond its channel.
type BindOption func(*binding)

// WithReconciler attaches the capability's checker: invoked by the proxy on
// every ambiguous outcome (an indeterminate result, a channel error), and on
// success too under [shadway.VerifyReadAfterWrite].
func WithReconciler(rec shadway.Reconciler) BindOption {
	return func(b *binding) { b.reconciler = rec }
}

// WithVerification sets when the binding's reconciler runs beyond the
// ambiguous cases (see [shadway.VerificationPolicy]). A policy that requires
// checking is rejected at Bind time if no reconciler accompanies it — a
// verification promise with nothing to keep it is a configuration bug, and it
// fails at the composition root, not on the first high-consequence action.
func WithVerification(policy shadway.VerificationPolicy) BindOption {
	return func(b *binding) { b.policy = policy }
}

// WithActions declares the capability's action vocabulary. Once bound, the
// proxy validates every proposal against it BEFORE resolving a credential: an
// undeclared action or a param violating its spec is rejected with a stable
// code ([ErrCodeUnknownAction], [ErrCodeInvalidParams]) and the channel is
// never invoked. This makes shape validation an SDK invariant instead of
// per-channel discipline — a hallucinated action name or a smuggled parameter
// dies in the deterministic layer, and can never cause a credential read.
//
// A binding without a vocabulary skips shape validation. That permissiveness
// is transitional, for channels that predate vocabularies; new providers
// declare one (the provider package's Bind requires it), and the conformance
// harness proves it is enforced.
func WithActions(v shadway.Vocabulary) BindOption {
	return func(b *binding) { b.vocab, b.hasVocab = v, true }
}

// Bind makes ch the executor for every action in the capability namespace. It
// returns an error if capability is empty, ch is nil, the capability is
// already bound ([ErrDuplicateBinding]) — binding never silently replaces a
// channel that may already be in use — or an option promises something its
// binding cannot keep (a verification policy with no reconciler; a vocabulary
// declared for a different capability than the one being bound).
func (r *Registry) Bind(capability string, ch shadway.Channel, opts ...BindOption) error {
	if capability == "" {
		return fmt.Errorf("channel: capability is required")
	}
	if ch == nil {
		return fmt.Errorf("channel: %q: channel is nil", capability)
	}
	b := binding{ch: ch}
	for _, opt := range opts {
		opt(&b)
	}
	if b.policy != shadway.VerifyNone && b.reconciler == nil {
		return fmt.Errorf("channel: %q: verification policy %s requires a reconciler",
			capability, b.policy)
	}
	if b.hasVocab && b.vocab.Capability() != capability {
		return fmt.Errorf("channel: %q: vocabulary declares capability %q",
			capability, b.vocab.Capability())
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byCapability[capability]; exists {
		return fmt.Errorf("channel: %q: %w", capability, ErrDuplicateBinding)
	}
	r.byCapability[capability] = b
	return nil
}

// BindFallback makes ch the executor for every action whose namespace has no
// static binding. It exists for capabilities defined at runtime rather than at
// the composition root: a workspace's own actions, whose names are chosen by
// its builders, are all realized by one generic channel that resolves the
// pinned definition at dispatch. The channel must refuse an action it has no
// definition for, exactly as an unbound namespace would be refused. A static
// binding always wins, so a fallback can never shadow a first-party channel.
// It may be set once ([ErrDuplicateBinding] otherwise).
func (r *Registry) BindFallback(ch shadway.Channel, opts ...BindOption) error {
	if ch == nil {
		return fmt.Errorf("channel: fallback channel is nil")
	}
	b := binding{ch: ch}
	for _, opt := range opts {
		opt(&b)
	}
	if b.policy != shadway.VerifyNone && b.reconciler == nil {
		return fmt.Errorf("channel: fallback: verification policy %s requires a reconciler", b.policy)
	}
	if b.hasVocab {
		return fmt.Errorf("channel: fallback: a vocabulary names one capability and cannot cover every namespace")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fallback != nil {
		return fmt.Errorf("channel: fallback: %w", ErrDuplicateBinding)
	}
	r.fallback = &b
	return nil
}

// Lookup returns the channel bound for capability and whether one was found.
func (r *Registry) Lookup(capability string) (shadway.Channel, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.byCapability[capability]
	return b.ch, ok
}

// lookupBinding returns the full binding, for the proxy: the static binding
// for the namespace, else the fallback. Lookup deliberately does not consult
// the fallback, so "is this namespace's provider deployed?" stays a question
// about static bindings.
func (r *Registry) lookupBinding(capability string) (binding, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if b, ok := r.byCapability[capability]; ok {
		return b, true
	}
	if r.fallback != nil {
		return *r.fallback, true
	}
	return binding{}, false
}

// ExecuteRequest is one authorized action to run against the channel bound to
// its capability.
type ExecuteRequest struct {
	// Capability is the namespace to route by — the caller passes the judged
	// action's own [shadway.Action.Capability], so the routing and the authority
	// decision can never diverge on what kind of work this is.
	Capability string

	// Action is the effect to execute — the same action the gateway judged.
	Action shadway.Action

	// Decision is the gateway's verdict for Action. The proxy executes only when
	// it is Allow; the caller MUST pass the decision produced for this exact
	// action, so that the Allow check is meaningful.
	Decision shadway.Decision

	// CredentialRef is the handle for the credential this action needs — taken
	// from the task's [shadway.Grant] for the capability and resolved through the
	// [Resolver]. Leave it empty for an action that needs no credential; the
	// channel is then called with a zero credential.
	CredentialRef string

	// IdempotencyKey is the deterministic dedup token for this one action attempt
	// (see [shadway.Channel]). The durable loop supplies it; the proxy forwards it
	// verbatim to the channel and never interprets it. It exists so a workflow
	// replay after a crash cannot cause the channel's external effect to run twice.
	// Empty is allowed for a channel whose effect is naturally idempotent.
	IdempotencyKey string

	// EphemeralInputRef names encrypted, one-use human input that may be consumed
	// only after every policy and shape interlock passes. The opaque reference is
	// safe in durable workflow state; its plaintext is not.
	EphemeralInputRef string

	// Authority carries the governing mandate's constraints to the channel, so a
	// channel that delegates to an autonomous sub-agent can bind it to the same
	// "never" list the gateway enforces on the coarse action (see [shadway.Authority]).
	// The caller populates it from the task's mandate; the proxy forwards it verbatim.
	Authority shadway.Authority

	// ParentOperationID and OriginInvocationID are backend-owned origin context for
	// an action a live operation invoked mid-flight. The proxy forwards them verbatim
	// to the channel on the [shadway.Execution], where a channel that places a durable
	// operation stamps them on the child it creates. Both are empty for an ordinary
	// action; neither is ever model-authored.
	ParentOperationID  string
	OriginInvocationID string
}

// Proxy executes authorized actions and is the only component that attaches
// credentials. Construct it with [NewProxy].
type Proxy struct {
	registry               *Registry
	resolver               Resolver
	ephemeralInputResolver EphemeralInputResolver
	protectedMaterializer  ProtectedMaterializer
}

// ProtectedMaterializer turns an authorized disclosure into the value it permits,
// for the one execution that carries it, and records whether the value reached
// the sink. The proxy materializes into [shadway.Execution.Protected] just before
// the channel call and clears it after; the value never enters the durable action.
// The hosted runtime binds the disclosure broker to it.
type ProtectedMaterializer interface {
	// Materialize returns the value the authorization permits. It is idempotent on
	// the authorization, so a crash-replay of the same execution re-materializes the
	// same value rather than issuing a new disclosure.
	Materialize(ctx context.Context, authorizationID string) (protecteddata.Plaintext, error)
	// MarkDelivered records that the value reached the sink; MarkUnknown records that
	// its arrival is indeterminate after a transport error. Both are idempotent.
	MarkDelivered(ctx context.Context, authorizationID string) error
	MarkUnknown(ctx context.Context, authorizationID string) error
}

// ProxyOption configures optional execution boundaries without breaking the
// simple constructor used by providers that need no ephemeral human input.
type ProxyOption func(*Proxy)

// WithEphemeralInputResolver enables opaque approval input references.
func WithEphemeralInputResolver(resolver EphemeralInputResolver) ProxyOption {
	return func(proxy *Proxy) { proxy.ephemeralInputResolver = resolver }
}

// WithProtectedMaterializer enables materializing protected disclosures at the
// execution boundary. A proxy without one refuses any action that carries a
// protected disclosure, so a protected value is never sent as its bare alias.
func WithProtectedMaterializer(materializer ProtectedMaterializer) ProxyOption {
	return func(proxy *Proxy) { proxy.protectedMaterializer = materializer }
}

// NewProxy returns a proxy backed by registry and resolver. registry is
// required. resolver may be nil only if no request will ever carry a
// CredentialRef; a request that references a credential with a nil resolver is a
// configuration error and fails at execution time.
func NewProxy(registry *Registry, resolver Resolver, opts ...ProxyOption) (*Proxy, error) {
	if registry == nil {
		return nil, fmt.Errorf("channel: registry is required")
	}
	proxy := &Proxy{registry: registry, resolver: resolver}
	for _, opt := range opts {
		opt(proxy)
	}
	return proxy, nil
}

// ExecuteOutcome is one execution's full account: the transport's result, and
// — when the binding's reconciliation ran — the post-hoc judgment of what is
// actually true. The two travel together but are never merged: the caller
// records them as distinct ledger entries (action.executed vs
// action.reconciled), which is what keeps "the API answered" and "the thing
// happened" permanently distinguishable.
type ExecuteOutcome struct {
	Result shadway.Result
	// Observation is non-nil exactly when the binding's reconciler ran (see
	// Execute for when that is).
	Observation *shadway.Observation
	// DeferUntil, when non-zero, means platform admission deferred this effect: it
	// did not run, was charged nothing, and the same action should be re-attempted
	// after this time. It is the durable-wait signal an admission-aware Executor
	// returns instead of an error, so DBOS records a normal step rather than
	// retrying a failed one; the transport (channel.Proxy) never sets it, because
	// by the time transport runs the effect has already been admitted.
	DeferUntil time.Time
}

// Execute runs one authorized action against its channel, attaching a credential
// if the action references one.
//
// The order of operations is the security contract, and it is deliberate:
//
//  1. Refuse unless the decision is Allow. This happens BEFORE any credential is
//     touched, so a denied or paused action never causes a secret to be read
//     from the vault, let alone handed to a channel.
//  2. Route to the channel bound for the capability, failing if none is.
//  3. Validate the action against the binding's declared vocabulary, when one
//     was bound (see [WithActions]). A violation is returned as a recorded
//     result — [ErrCodeUnknownAction] or [ErrCodeInvalidParams], with the
//     violations in Output — not a Go error, so the loop records it and the
//     planner corrects course. Like the interlock, this precedes credential
//     resolution: a malformed proposal can never cause a secret to be read.
//     The gateway is not involved — it judges what the mandate PERMITS;
//     the vocabulary judges what the channel ACCEPTS.
//  4. Resolve the credential reference, if any, through the resolver.
//  5. Invoke the channel with the action and the resolved credential.
//  6. Reconcile, when the binding has a [shadway.Reconciler] and the outcome
//     calls for it — inside the same call, while the resolved credential is
//     still live, because checking an effect (reading the Sent folder,
//     fetching the run artifact) needs the same access performing it did.
//
// Reconciliation runs on: an indeterminate failure (the channel said "I don't
// know if it landed"), a channel transport error (same ignorance, harder
// shape), and — under [shadway.VerifyReadAfterWrite] — a clean success. A
// definitive failure (auth rejected; the effect certainly didn't happen) is
// not reconciled: there is nothing to find out. A channel error with no
// reconciler propagates as an error exactly as before; WITH a reconciler it
// is converted into an indeterminate result plus whatever the checker
// found — which is the whole point: a timeout stops being fatal the moment
// something can go look.
//
// If the reconciler itself fails, the observation degrades to
// [shadway.ObservationUnknown] with the failure as evidence — a broken
// checker must not kill a run, and "we still don't know" is the truthful
// account of that situation.
//
// The resolved credential is confined to this call: it is never logged, never
// written to the returned outcome, and not retained after the channel and
// reconciler return. Recording the outcome to the ledger is the caller's
// responsibility, not the proxy's — the caller holds the mandate version and
// full context the ledger entries need.
func (p *Proxy) Execute(ctx context.Context, req ExecuteRequest) (ExecuteOutcome, error) {
	if req.Capability == "" {
		return ExecuteOutcome{}, fmt.Errorf("channel: request capability is required")
	}

	// 1. Credential interlock: authorization is checked before anything else, so
	// a non-Allow verdict cannot cause a credential read.
	if req.Decision.Verdict != shadway.Allow {
		return ExecuteOutcome{}, fmt.Errorf(
			"channel: %q action %q (verdict %s): %w",
			req.Capability, req.Action.Name, req.Decision.Verdict, ErrNotAllowed)
	}

	// 2. Route.
	b, ok := p.registry.lookupBinding(req.Capability)
	if !ok {
		return ExecuteOutcome{}, fmt.Errorf("channel: %q: %w", req.Capability, ErrNotBound)
	}

	// 3. Shape validation against the declared vocabulary — before the
	// credential is resolved, so a malformed proposal never touches the vault.
	if b.hasVocab {
		if violations := b.vocab.Validate(req.Action); len(violations) > 0 {
			code := ErrCodeInvalidParams
			if violations[0].Code == shadway.ViolationUnknownAction {
				code = ErrCodeUnknownAction
			}
			return ExecuteOutcome{Result: shadway.Result{
				OK:     false,
				Err:    code,
				Output: map[string]any{"violations": violations},
			}}, nil
		}
		// The registered vocabulary, not the model, owns effect classification.
		// Stamp legacy/unstamped requests and reject a conflicting classification.
		spec, _ := b.vocab.Spec(req.Action.Name)
		if req.Action.Effect == "" {
			req.Action.Effect = spec.Effect
		} else if spec.Effect != "" && req.Action.Effect != spec.Effect {
			return ExecuteOutcome{Result: shadway.Result{
				OK: false, Err: ErrCodeInvalidParams,
				Output: map[string]any{"violations": []shadway.Violation{{Code: shadway.ViolationInvalidValue, Key: "effect"}}},
			}}, nil
		}
		// Defense in depth for callers that evaluated an unstamped action. The
		// normal agent resolver runs this before the gateway so a recoverable
		// integrity violation becomes an approval; the proxy still refuses to
		// execute if a custom caller skipped that layer.
		if disposition, reason := shadway.EvaluateActionSecurity(req.Action); disposition == shadway.SecurityDeny ||
			(disposition == shadway.SecurityPause && req.Decision.Reason != "human_approved") {
			return ExecuteOutcome{}, fmt.Errorf("channel: %q action %q (%s): %w", req.Capability, req.Action.Name, reason, ErrNotAllowed)
		}
	}

	// 4. Resolve credentials just-in-time, only for an allowed action.
	var creds shadway.Credentials
	if req.CredentialRef != "" {
		if p.resolver == nil {
			return ExecuteOutcome{}, fmt.Errorf(
				"channel: %q: action references credential %q but no resolver is configured",
				req.Capability, req.CredentialRef)
		}
		resolved, err := p.resolver.Resolve(ctx, req.CredentialRef)
		if err != nil {
			// The ref is safe to include; the secret behind it is not, and is not
			// part of err here.
			return ExecuteOutcome{}, fmt.Errorf("channel: %q: resolve credential %q: %w",
				req.Capability, req.CredentialRef, err)
		}
		creds = resolved
	}

	// 5. Resolve ephemeral human input only after every policy, route, shape, and
	// credential interlock has passed. Keep the encrypted source until this call
	// returns so a process crash can safely replay the provider's idempotent call.
	var ephemeralInputs map[string]string
	if req.EphemeralInputRef != "" {
		if p.ephemeralInputResolver == nil {
			return ExecuteOutcome{}, fmt.Errorf(
				"channel: %q: action references ephemeral input but no resolver is configured",
				req.Capability,
			)
		}
		resolved, err := p.ephemeralInputResolver.ResolveEphemeral(ctx, req.EphemeralInputRef)
		if err != nil {
			return ExecuteOutcome{}, fmt.Errorf(
				"channel: %q: resolve ephemeral input: %w",
				req.Capability,
				err,
			)
		}
		ephemeralInputs = resolved
		defer clear(ephemeralInputs)
	}

	// 5b. Materialize any protected values this action discloses, keyed by the alias
	// they stand in for. Like the credential and ephemeral input, the plaintext
	// lives only for this call: a defer clears each. An action that carries a
	// disclosure with no materializer configured is refused, so a protected value is
	// never sent as its bare alias.
	var protected map[string]protecteddata.Plaintext
	if len(req.Action.ProtectedDisclosures) > 0 {
		if p.protectedMaterializer == nil {
			return ExecuteOutcome{}, fmt.Errorf(
				"channel: %q: action discloses a protected value but no materializer is configured",
				req.Capability,
			)
		}
		protected = make(map[string]protecteddata.Plaintext, len(req.Action.ProtectedDisclosures))
		defer func() {
			for _, pt := range protected {
				pt.Clear()
			}
		}()
		for _, disclosure := range req.Action.ProtectedDisclosures {
			value, err := p.protectedMaterializer.Materialize(ctx, disclosure.AuthorizationID)
			if err != nil {
				return ExecuteOutcome{}, fmt.Errorf(
					"channel: %q: materialize protected %q: %w", req.Capability, disclosure.ParamKey, err,
				)
			}
			protected[disclosure.Alias] = value
		}
	}

	// 6. Execute. From here the credential and ephemeral input live only inside the channel call
	// (and, below, the reconciler's). The idempotency key and authority ride
	// along verbatim; the proxy never inspects either.
	ex := shadway.Execution{
		Action:             req.Action,
		Credentials:        creds,
		EphemeralInputs:    ephemeralInputs,
		Protected:          protected,
		IdempotencyKey:     req.IdempotencyKey,
		Authority:          req.Authority,
		ParentOperationID:  req.ParentOperationID,
		OriginInvocationID: req.OriginInvocationID,
	}
	result, execErr := b.ch.Execute(ctx, ex)
	// Record whether each disclosed value reached its sink: delivered on a clean
	// return, unknown when the transport error left the effect indeterminate. The
	// marks are idempotent, so a replay re-records the same outcome.
	for _, disclosure := range req.Action.ProtectedDisclosures {
		var markErr error
		if execErr != nil {
			markErr = p.protectedMaterializer.MarkUnknown(ctx, disclosure.AuthorizationID)
		} else {
			markErr = p.protectedMaterializer.MarkDelivered(ctx, disclosure.AuthorizationID)
		}
		if markErr != nil {
			return ExecuteOutcome{}, fmt.Errorf(
				"channel: %q: mark protected %q: %w", req.Capability, disclosure.ParamKey, markErr,
			)
		}
	}
	if execErr != nil {
		if b.reconciler == nil {
			return ExecuteOutcome{}, fmt.Errorf("channel: %q action %q: %w",
				req.Capability, req.Action.Name, execErr)
		}
		// A transport error with a checker available: the effect is unknown, not
		// failed — record that honestly and go look.
		result = shadway.Result{OK: false, Err: "execution_error", Indeterminate: true}
	}
	// Provider output is external data. A trusted adapter may supply a narrower
	// label explicitly; every otherwise-unlabelled value defaults to
	// untrusted/public before it can re-enter planner context.
	if len(result.Output) > 0 {
		if result.OutputLabels == nil {
			result.OutputLabels = make(map[string]shadway.SecurityLabel, len(result.Output))
		}
		for key := range result.Output {
			if _, labelled := result.OutputLabels[key]; !labelled {
				result.OutputLabels[key] = shadway.SecurityLabel{
					Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic,
					Sources: []shadway.ProvenanceRef{{Kind: "execution", Ref: req.IdempotencyKey}},
				}.Normalized()
			}
		}
	}

	outcome := ExecuteOutcome{Result: result}

	// 7. Reconcile when the outcome is ambiguous, or on success when the
	// binding demands its work be checked.
	ambiguous := execErr != nil || (!result.OK && result.Indeterminate)
	verifySuccess := result.OK && b.policy == shadway.VerifyReadAfterWrite
	if b.reconciler != nil && (ambiguous || verifySuccess) {
		obs, err := b.reconciler.Reconcile(ctx, ex, result, execErr)
		if err != nil {
			obs = shadway.Observation{
				Status:   shadway.ObservationUnknown,
				Evidence: "reconciler failed: " + err.Error(),
			}
		}
		outcome.Observation = &obs
	}
	return outcome, nil
}
