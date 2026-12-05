# The provider standard

This directory holds Shadway's providers: the modules that connect a capability
(`email`, `browser`, `phone`, `sms`) to the outside world. This document is
**normative** — a provider that doesn't follow it doesn't merge. The review
checklist at the bottom is the PR template.

The rule the whole directory exists to keep: **the capability is the identity;
the vendor is an implementation detail.** SDK core never names a vendor.
Providers are where vendor code lives — confined to `internal/`, so Go's
visibility rules (not discipline) guarantee no consumer can reach it, and
swapping the vendor behind a capability is an internal change.

## What a provider is

Two halves around one capability, delivered as one
[`provider.Descriptor`](../provider/provider.go):

1. **Execute** — a `shadway.Channel` for the capability's action vocabulary,
   plus the declared `shadway.Vocabulary` the proxy validates every proposal
   against. The channel's job is faithful execution; shape policy lives in the
   spec, authority lives in the mandate, and the channel owns neither.
2. **Ingress** (optional) — a `provider.Translator` that turns the vendor's
   webhooks into `ingress.RawEvent`s with correlation keys, plus the declared
   `provider.EventSpec`s documenting every kind it emits.

A composition root consumes a provider in one line —
`provider.Bind(registry, p.Descriptor())` — which refuses a descriptor missing
any piece of its contract.

## Module layout

Module path `github.com/shadwayhq/shadway-runtime/providers/<capability>`, own `go.mod`,
dependencies: the core SDK and the standard library. **Nothing else.** A vendor
whose API needs a client gets a hand-written one in `internal/`.

File names are fixed so every provider reads the same:

| File | Contents |
|---|---|
| `doc.go` | Package doc: the two halves, the output contract, idempotency semantics, the authority note, and the composition-root wiring recipe |
| `provider.go` | `Config`, `New(Config) (*Provider, error)`, `(*Provider).Descriptor()` |
| `actions.go` | The exported vocabulary: `var Actions = shadway.MustVocabulary(...)` |
| `types.go` | The provider's vendor-free value types |
| `ref.go` | Credential-ref pack/parse; the format is documented on the pack function |
| `store.go` | App-backed ports (narrow interfaces) + record types + sentinel `ErrNotFound` |
| `channel.go` | The `shadway.Channel` implementation |
| `reconcile.go` | The `shadway.Reconciler`, when the provider has one |
| `webhook.go` | The `provider.Translator`, when the provider has ingress |
| `connect.go` | Optional account-connection lifecycle: `BeginConnect`, `EnableInbound` (conventional names) |
| `example_test.go` | A compiling composition-root wiring recipe |
| `conformance_test.go` | `providertest.RunProvider` over the provider's fake backend |
| `internal/guard/guard_test.go` | The standalone dependency guard (below) |
| `internal/<vendor>/` | All vendor code: client, webhook verification, wire types |
| `internal/<vendor>test/` | The `httptest` fake backend the provider's own tests run against |

Registration (nested modules are invisible to the core module's tooling — each of
these is mandatory or the module silently escapes CI):

- `Makefile`: add explicit `build`, `test`, `vet`, `tidy`, and `guard` commands for
  `providers/<capability>` with `GOWORK=off`.

## Naming

- Actions: `capability.verb`, snake_case verb (`email.send`,
  `browser.start_run`). Enforced by `NewVocabulary`.
- Param and output keys: snake_case. Enforced by `NewVocabulary`.
- Event kinds: `capability.past_tense` (`email.received`, `phone.call_ended`).
- Descriptor `Name` equals the capability. It becomes `RawEvent.Provider` — the
  dedupe namespace — and recorded identity must survive a vendor swap.
  Enforced by `Descriptor.Validate`.
- Error strings: prefixed `"<capability>: "`. Failure modes callers branch on
  are `errors.Is`-able package-level sentinels.
- Proof URIs: vendor-neutral, `<capability>://<noun>/<id>`
  (`email://message/abc123`). A Proof is a pointer into the provider's own
  namespace, not a vendor URL.
- No vendor token (name, product, domain) in any exported identifier, file
  name outside `internal/`, or doc sentence describing the public API. The doc
  may name the vendor once, in the paragraph explaining what `internal/`
  currently wraps and why.

## Error vocabulary

- Shape rejections belong to the SDK: `unknown_action` and `invalid_params`
  are produced by the proxy from the declared vocabulary. Providers never
  re-implement or pre-empt them.
- Channel failures are a **closed set** of stable `Result.Err` codes,
  documented in `doc.go` (the deck channel's `failure_reason` codes are the
  precedent). Never a raw vendor error string — those go in logs, not results.
- `Result.Indeterminate` is used honestly: `true` exactly when the effect may
  have landed but the channel cannot know (timeout after dispatch, 5xx). A
  definitive failure (auth rejected, validation) leaves it false. This is what
  routes ambiguity to the reconciler instead of a blind retry.

## Idempotency

Every action declared `Idempotent: false` performs an external mutation, and
its channel MUST honor `Execution.IdempotencyKey`: a replay of the same key
returns the original outcome without performing the effect again. The strategy
is the provider's (vendor idempotency key, store-backed two-phase intent
record, or both) but it is **documented in `doc.go` and proven by the
conformance harness's replay test**. If the vendor offers no idempotency
support, the floor is an atomic, store-backed at-most-once claim (claim key →
dispatch → record outcome). An interrupted attempt is probed and adopted when
found; an inconclusive probe stays indeterminate and MUST NOT dispatch the
same key again. Retrying the business effect is a new governed action, not an
infrastructure side effect.

## Credentials and authority

- The channel receives secrets only via `Execution.Credentials`, resolved by
  the app's `channel.Resolver` from the packed ref format `ref.go` defines.
  Construction-time config (a vendor API key) enters through `Config` at the
  composition root and is never per-task, never logged, never in a `Result`.
- Nothing credential-shaped ever appears in `Result.Output`, error strings, or
  event payloads. The harness deep-walks outputs for leaks; reviewers walk
  error paths.
- `doc.go` states how `Execution.Authority` is handled. A provider that drives
  an autonomous sub-agent MUST forward `Authority.Prohibitions` into its
  guardrails. A provider with no sub-agent states that the obligation is
  vacuous — explicitly, so the reviewer knows it was considered, not missed.

## Ingress

- Verify authenticity **before** parsing content. Signature scheme details
  live in `internal/<vendor>/webhook.go`; tolerance windows are constants with
  rationale.
- `ProviderEventID` is the vendor's retry-stable delivery identifier. If the
  vendor re-keys redeliveries, derive a stable one and document it.
- Payloads are compact and normalized to the declared `EventSpec` — the router
  clips history notes at 2KB, and bulky raw material belongs behind `Proof`,
  not in the payload.
- Every request and response path has an explicit byte ceiling. Parameter
  `MaxLen` is the early model-facing guard; HTTP/body limits are defense in
  depth; collection outputs are paginated or clipped with truncation disclosed.
- The translator takes `now` from the edge; providers never read wall clocks
  in SDK-facing paths.

## Tests

- Table-driven throughout, real fakes over mocks, no network, no vendor
  sandbox: the provider's own `internal/<vendor>test` httptest server is the
  backend.
- `conformance_test.go` runs `providertest.RunProvider` — non-negotiable. It
  proves: the descriptor validates; undeclared actions and malformed params
  are rejected with zero dispatches and zero credential reads; every
  non-idempotent action replays without double-dispatch; outputs stay inside
  the declared contract and leak no credential; the translator's event IDs are
  redelivery-stable and its kinds/payloads match the declared specs.
- `internal/guard/guard_test.go` mirrors the core module's import guard
  (denies the app module), because nested modules escape the parent's guard.
  Keep the module's `internal/guard` dependency allowlist for the same reason.

## Review checklist

- [ ] `Descriptor().Validate()` passes; `provider.Bind` is the only wiring the
      example shows
- [ ] Vocabulary built via `MustVocabulary` in `actions.go`; every declared
      action implemented; every implemented action declared
- [ ] No vendor token in the public surface (identifiers, file names, docs)
- [ ] Replay test proves single dispatch per idempotency key; recovery path
      for interrupted attempts exists and is tested
- [ ] Credential-leak walk clean (harness) and error paths reviewed by hand
- [ ] `Result.Err` codes are a closed, documented set; `Indeterminate` honest
- [ ] `doc.go` covers the output contract, idempotency strategy, and the
      authority note (even if vacuous)
- [ ] Sentinel errors for branchable failures; `"<capability>: "` prefixes
- [ ] Ingress: verify-before-parse; retry-stable `ProviderEventID`; payload ⊆
      declared `EventSpec`
- [ ] `Makefile` (`build`/`test`/`vet`/`tidy`/`guard`) updated
- [ ] `gofmt -l` clean and `go vet` clean in the module
