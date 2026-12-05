# Phase 8: durable meaning and information-flow safety

Phase 8 is implemented in the runtime and hosted backend. An SDK consumer still
creates an agent, grants capabilities, creates a mandate, and consumes its
events. They do not configure a prompt-injection scanner, provenance database,
retry loop, or delegation token.

## Prompt-injection boundary

Shadway treats model output as a proposal, never authority. The hosted action
resolver deletes model-authored security metadata and reconstructs it from the
task's pinned capability revision and durable provider results. Every value has
an integrity label, confidentiality label, audience, and provenance pointers.
Derived values join their source labels.

The enforcement order is:

1. resolve the action effect from the pinned capability revision;
2. trace parameter values and substrings back to provider output;
3. infer the external audience and apply confidentiality constraints;
4. deny disallowed data flows, or pause consequential actions influenced by
   unverified data;
5. apply the signed mandate's normal capability, rule, spend, time, and count
   policy;
6. validate against the provider vocabulary before resolving credentials;
7. execute with one idempotency key, then reconcile and record evidence.

Human approval may clear an integrity pause for that exact action. It cannot
clear a confidentiality denial. This keeps approval useful without turning it
into a general security bypass.

Hosted approvals bind the decision to a SHA-256 digest of the original full
workflow action. Public approval arguments redact non-public values, while the
waiting workflow recomputes the digest before execution. A changed approval row,
replayed decision, or substituted display payload therefore cannot authorize a
different effect.

This is defense in depth, not a claim that arbitrary natural-language content
can be perfectly classified. The hard guarantees come from deterministic
authority, value-flow, audience, credential, and idempotency enforcement. The
compiler also presents external content as untrusted data, but prompt wording is
not counted as a security control.

## Long-lived state

The durable unit is the mandate, not a model process or transcript. The default
compiler bounds history to the most recent 64 events and always carries:

- current facts projected from immutable claims;
- verification records and open conflicts;
- active commitments and their lifecycle;
- counterparties, verified channels, and negotiation state;
- a small working plan.

Claims retain origin, provenance, freshness, parents, and counterparty. A new
verified value that disagrees with an existing verified claim opens a two-sided
conflict; it does not overwrite either side. Freshness changes the current
projection to stale without mutating the original claim.

## Recovery and delegation

Recovery conditions are classified as temporary denial, definitive failure,
indeterminate effect, verification refuted/unknown, or security violation. The
signed mandate may map them to retry, reconcile, replan, escalate, or abort with
attempt budgets. Safe defaults distinguish reads from effects, and every choice
is stored in the hash-chained ledger.

Autonomous providers receive a signed delegation chain rooted in the verified
mandate. Each link may only remove capabilities, add prohibitions, lower spend,
shorten expiry, and change the subject. Retell and Browserbase receive this chain
with the vendor request. Twilio uses the same governed/idempotent channel path
but does not need to delegate to a sub-agent.

## SDK and response compatibility

Hosted SDK interaction is unchanged. Phase 8 adds no required request field and
no new setup step. Existing event variants remain valid.

The Go embedding surface has additive fields:

- `Action.effect`, `Action.param_labels`, and `Action.audience`;
- `Result.output_labels`;
- `Mandate.recovery`;
- `Event.recovery` and the expanded semantic state types;
- `Execution.authority.delegation` for autonomous provider adapters.
- `Signal.input_ref` and `Signal.action_digest`, which the hosted backend owns;
- `Execution.ephemeral_inputs` and the optional proxy input resolver for one-shot
  values that must never enter durable workflow state or model context;
- the optional agent ephemeral-input cleaner, which removes encrypted input in a
  separate durable step after the provider outcome is checkpointed.

These are additive. The public approval API response shape is unchanged. Hosted
approval inputs are stored only as short-lived, tenant- and record-bound
AES-256-GCM ciphertext, resolved after every policy/shape interlock, and removed
after the idempotent provider call is durably checkpointed.

Hosted consumers should not set the security fields; shadwayd replaces them.
Direct embedders may omit all of them for backward-compatible literal-only
behavior. Readers must continue ignoring unknown JSON fields, as required by the
versioned API contract.

## Provider rules

Provider adapters label authenticated structural output (IDs, status, delivery
metadata) as trusted and human/web content as untrusted. The proxy supplies an
untrusted default for any output a provider forgets to label. Retell (`phone`),
Browserbase (`browser`), Twilio (`sms`), and the existing email provider use the
same descriptor, vocabulary, credential, reconciliation, and provenance path.

The design follows the data/control separation and provenance lessons from
CaMeL, FIDES-style defense in depth, and capability-token attenuation. Provider
wire behavior is kept behind injected clients so vendor API revisions do not
change the SDK contract.
