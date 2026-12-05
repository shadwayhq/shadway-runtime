# Deploying the admission-control wake-sequence changes

Admission phases 3–5 insert new steps into the durable agent loop: the `dbos.Recv`
wait (and its clock reads) that a platform deferral parks on. DBOS pins each
workflow to the application version it started on and replays a recovered workflow
step-by-step against its recorded history, so inserting steps mid-loop makes an
in-flight run from an older deploy incompatible with a worker running the new code:
the history says the next step was a provider call, the new code wants a wait, and
the two disagree.

Shadway agents live for weeks (a task parked on a phone reply, an email answer), so
"bump the version and swap the workers" strands every long-running task on a version
that no longer has workers. This is the policy for evolving the loop without
stranding them.

## The pinned SDK

`github.com/dbos-inc/dbos-transact-golang v1.0.0` exposes all three mechanisms
below:

- `dbos.Patch(ctx, name) (bool, error)` and `dbos.DeprecatePatch(ctx, name)` —
  gated behind `Config.EnablePatching`. A `Patch` that returns false consumes no
  step, so a workflow recorded before the patch existed is unaffected.
- `ForkWorkflow` — fork a workflow from a step onto another code version.
- application-version inspection and `ListWorkflows` — to see what is still pinned
  to an old version.

## Three-tier policy

Do not build a general "migrate an arbitrary in-flight workflow" subsystem. Pick the
tier the change fits.

1. **Patch-compatible step-sequence change → `dbos.Patch`.**
   Wrap the newly inserted path in a named patch:

   ```go
   patched, err := dbos.Patch(ctx, "admission-durablewait")
   if err != nil { return err }
   if patched {
       // new code: the durable admission wait
   } else {
       // old code: the pre-admission behavior this deploy replaced
   }
   ```

   A workflow that already passed this point replays the old branch; a new one, or
   one that reaches the point after the deploy, takes the new branch. The same
   worker fleet recovers both. Once `ListWorkflows` shows no workflow can still hold
   the old shape, `DeprecatePatch` and later delete the branch. Using this tier for
   phases 3–5 requires setting `EnablePatching` on the scheduler's DBOS config and
   keeping the pre-admission code path alive behind the patch until it drains.

2. **Fundamentally incompatible change → AppVersion + blue/green drain.**
   Deploy the new version, route new work to it, and keep a minimal old-version
   **drain pool** (at least one worker, no new work) alive to finish workflows
   pinned to the old version. Poll active old-version workflows; when none remain,
   retire the pool. The drain pool is idle and cheap once load moves off it — do not
   keep a full-sized old deployment alive for one straggler.

3. **Exceptional stuck/buggy old workflow → `ForkWorkflow`.**
   A workflow's version cannot be changed in place. For a run that cannot reasonably
   drain, fork it from a step onto the current version. This is the escape hatch,
   not the routine path.

## For the admission phases

The admission-wait insertion (P3 gate wait, P4b effect-execute wait) is the kind of
change tier 1 is meant for: old runs that already dispatched an action replay their
old history, and a run that reaches a newly deferrable action after the deploy takes
the new wait. Batch P3–P5 into as few version bumps as possible.

The default is **tier 1 (patch)** for the batched wake-sequence change, with **tier
2 (blue/green drain)** as the fallback and tier 3 (fork) as the escape hatch for a
stuck run either way.

Tier 1 is implemented:

- The scheduler enables `EnablePatching` (it requires a set `ApplicationVersion`,
  which is always present). See `scheduler.go`.
- The gate-side wait (`agent.admit`) is wrapped in the named patch
  `admission-gate-wait`, preserving the pre-admission branch: a run mid-way through
  the old recovery handling of a temporal denial replays that shape, while a run
  that reaches a denial after the deploy takes the wait.
- The effect-side wait (`agent.executeAdmitted`, P4b) is **not** patched, and does
  not need to be: its steps are appended after the replay frontier rather than
  inserted into recorded history, so it is already replay-compatible.

When phases 3–5 have shipped and `ListWorkflows` shows no run can still hold the
pre-patch shape, `DeprecatePatch("admission-gate-wait")` and later delete the old
branch.

## Phase 6 (provider breaker) needs no version bump

The provider circuit breaker is soft, in-process state; it changes no durable step
and no wake sequence. A breaker-only rollout is a plain restart with no AppVersion
concern. It is disabled by default (`SHADWAYD_PROVIDER_BREAKER_FAILURES=0`) and
today watches only the compute chokepoint. Two activation follow-ups remain: wiring
the same breaker around the effect-side provider call, and keying it by credential
account (the BYOK vs Shadway-managed split). Both wait on a credential-account
identity at the call sites — a separate gap from the tenant identity that Phase 8
threaded for compute.

## Phase 7 (observability and early wake)

Three pieces ship in P7, and only one touches the wake sequence.

**Observability meter and the LISTEN/NOTIFY listener** are additive and carry no
AppVersion concern. The meter is in-process soft state. The migration
(`0039_admission_notify.sql`) only adds two NOTIFY triggers; apply it before or with
the deploy. The wake service is a background goroutine that holds a dedicated LISTEN
connection and, on a freed capacity pool, wakes the operations parked on it before
their `retry_at` timeout would. Early wake is a pure latency optimization: every
parked operation still carries its own `dbos.Recv` timeout, so a lost or disabled
signal only delays a wake, it never loses one.

**The effect admit topic changed** from the wake- and action-scoped
`admit:effect:<taskID>:<wake>:<idx>` to `admit:effect:<operationID>`, so the wake
service — which reads only the operation id from the `admission_waits` registry —
can compute the exact topic a parked effect waits on. This changes an argument to an
existing `dbos.Recv`, not the step sequence, so it needs no patch. It is safe for
in-flight runs because early wake is new: nothing ever sent to the old effect-admit
topic, so no queued message is stranded, and a run recovered mid-park re-issues its
`Recv` on the new topic and still times out normally. The gate-side topic is
unchanged (gateway temporal denials write no wait row and are not early-woken).

One follow-up stays dormant: operation-internal effects (`opeff:` holders) park on
the operation driver's own topic, so the wake service skips them for now and lets
their timeout resume them. The policy-change invalidation hook is now wired (Phase
8) to the database-backed resolver's cache drop.

## Phase 8 (activation) — the plane goes live

Phases 0–7 built the mechanism dormant and behavior-preserving. Phase 8 turns it
on. None of it changes a durable step or the wake sequence, so it is a plain
restart with no AppVersion concern; the effect-wait insertion that did need the
tier-1 patch shipped back in P4b.

- **Compute is enforced.** Every inference site (planner, the resolver's research
  and synthesis passes, the verifier, the browser reasoner) threads the task's
  tenant identity onto the model call, and `computeFailClosed` is now true: a call
  reaching the decorator without an identity is refused as a wiring bug. A
  genuinely non-tenant platform inference must mark itself
  `admission.WithInternalCall`.

- **Reasonable default limits are seeded.** The compiled platform envelope now
  carries a per-org compute rate and a per-org effect rate (plus the existing edge
  rates), on the wildcard resource so one rule governs every model and action
  family. Sizes come from `SHADWAYD_ADMISSION_COMPUTE_ORG_PER_MINUTE` (default
  1200) and `SHADWAYD_ADMISSION_EFFECT_ORG_PER_MINUTE` (default 600); a zero omits
  the rule rather than denying all. Tune these for the deployment before rollout.

- **Per-org overrides bind live.** A database-backed resolver reads a seeded policy
  revision per org and mode, caches it for 30s, and drops the entry on the
  `admission_policy_changed` NOTIFY. Seed a revision with `InsertPolicyRevision` +
  `SetCurrentPolicy` (document authored in the `admission.MarshalPolicy` wire form);
  the effect transaction re-checks the epoch, so an urgent decrease binds at once.

- **The lease reaper runs.** A background pass reclaims capacity from expired
  leases and resumes timed-out waits, so an enforced capacity limit cannot leak a
  pool slot to a crashed holder.

Rollout order: apply migrations, set the `SHADWAYD_ADMISSION_*` sizes, restart. The
defaults are generous safety ceilings; watch the per-plane meter dump for
unexpected `defer`/`deny` counts and lower a per-org revision if a tenant needs
tightening.

Deferred activation work (a follow-up, not blocking this rollout): the effect-side
provider breaker and its credential-account keying (they need a credential-account
identity, distinct from the tenant identity threaded here); an effect capacity pool
keyed by provider account (needs that scope threaded onto effect requests, which
carry only an org scope today); and early-wake for `opeff:` operation-internal
effects.
