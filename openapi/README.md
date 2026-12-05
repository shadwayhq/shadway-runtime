# Shadway API contract

`openapi.yaml` is the canonical public product contract for Shadway. It is
designed first and implemented by `shadwayd`; it is never generated from Go
handlers or runtime structs.

The contract targets OpenAPI 3.1.2 and is the input to `sdkgen`, Shadway's
in-house SDK compiler. sdkgen generates the transport-facing core — typed
models, codecs, and operation metadata — which is an SDK foundation, not the
final developer experience. Language repositories add a hand-written, reviewed
layer for automatic idempotency, auto-pagination, typed event streaming, webhook
verification, capability registration, and test helpers.

## Contract rules

- A `Mandate` is the durable work resource. Internal workflows and runs are not
  public objects.
- Lifecycle transitions are commands. Authority changes are immutable mandate
  amendments.
- An `Operation` is a running unit of work, such as a live phone call. Its
  invocations (the actions it took) and needs (what it is blocked on) are
  readable, paginated collections. Each is a curated projection: it carries
  status, timing, and the human-readable ask, never an invocation's parameters
  or result, and never any lease, bound, or effect internals.
- Answering a need is the one write on that surface. It authorizes or denies a
  gated action, and for an input need delivers the value the operation asked
  for. The value is write-only: the server seals it on arrival, reads it once
  from the resuming action, and never returns it in a response, an event, or a
  log.
- Every mutation accepts `Idempotency-Key`; official SDKs supply one by default.
- Every response carries `Shadway-Request-Id`.
- Events are immutable discriminated unions with a monotonic sequence per
  mandate; the sequence orders events and lets a client notice a missing one, but
  is not guaranteed contiguous. Webhooks and SSE carry the same event object.
- List endpoints use one cursor envelope. SDKs hide cursor traversal normally.
- Resource payloads remain bounded; history, commitments, and evidence are
  separate paginated collections.
- Public schemas never expose durable-execution, storage, leasing, or model-loop
  mechanisms.

Run the contract policy checks with:

```sh
go test ./openapi
```

## Regenerating the SDKs

sdkgen reads this contract directly — there is no registry in between. From this
repository, regenerate an SDK and then run its check suite:

```sh
make generate-sdk                       # writes ../shadway-typescript/src/generated
cd ../shadway-typescript && npm run check
```

`make generate-sdk` runs the contract policy checks first, then renders the SDK
core with sdkgen. Only `src/generated` is rewritten; the hand-written owned layer
is never touched. When a contract change renames or requires a field, expect the
SDK's owned helpers, tests, or examples to need a matching manual edit — the
compile and test steps exist to catch exactly that.

Before publishing an SDK, inspect the generated happy paths. A successful
generator run is necessary, but the snippets must also read as the same
conceptual API in every language.
