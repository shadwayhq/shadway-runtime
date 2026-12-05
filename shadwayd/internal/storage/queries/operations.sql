-- operations is the durable execution plane beneath an Action: one row per
-- long-lived operation the runtime drives, made of individually claimed effects.
-- These queries are the storage primitives; the fence checks, transition
-- validation, and effect accounting live in Go (storage/operations.go), which
-- composes them under the operation row lock. sqlc only type-checks and codegens.

-- ClaimOperation inserts the operation when its execution key is absent and
-- returns the surviving row either way, plus whether this call inserted it. The
-- caller whose insert took the row placed the operation; a replay gets the
-- original back and creates nothing. The mandate-scope counters are bumped by the
-- store in the same transaction, only on a genuine insert.
-- name: ClaimOperation :one
insert into operations (
  id, execution_key, org_id, mode, task_id, mandate_id, agent_id,
  kind, run_mode, status, objective, authority_version, prohibitions,
  max_spend_minor, bounds, deadline_at, request_hash,
  parent_operation_id, origin_invocation_id
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
on conflict (execution_key) do update set execution_key = operations.execution_key
returning *, (xmax = 0) as inserted;

-- name: GetOperation :one
select * from operations where id = $1;

-- name: GetOperationForUpdate :one
select * from operations where id = $1 for update;

-- name: GetOperationByExecutionKey :one
select * from operations where execution_key = $1;

-- ListOperationsByMandate lists a mandate's operations, newest first, for the
-- public list endpoint.
-- name: ListOperationsByMandate :many
select * from operations
where mandate_id = $1
order by created_at desc, id desc;

-- ListOpenOperationsByTask returns a task's non-terminal operations, so the
-- parent's per-wake compile can batch a snapshot of everything still in flight.
-- name: ListOpenOperationsByTask :many
select * from operations
where org_id = $1 and mode = $2 and task_id = $3
  and status in ('queued', 'running', 'waiting_input', 'waiting_approval', 'paused')
order by created_at;

-- ListOperations pages a tenant's operations newest first for the public list
-- endpoint, optionally narrowed by lifecycle status and mandate. The keyset over
-- (created_at, id) makes the cursor stable across inserts.
-- name: ListOperations :many
select * from operations
where org_id = $1 and mode = $2
  and (cardinality(sqlc.arg('statuses')::text[]) = 0 or status = any(sqlc.arg('statuses')::text[]))
  and (sqlc.narg('mandate_id')::text is null or mandate_id = sqlc.narg('mandate_id')::text)
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (
      sqlc.narg('after_created')::timestamptz,
      sqlc.narg('after_id')::text
    )
  )
order by created_at desc, id desc
limit $3;

-- LockOperationLeaseSweep serializes capped lease sweeps across every worker
-- process for the rest of the transaction. The per-org cap is a count over the
-- whole table; without this lock two workers sweeping at once would each see the
-- same in-flight count and together claim past the cap. Sweeps are short and run
-- every few seconds per worker, so the serialization costs nothing measurable.
-- name: LockOperationLeaseSweep :exec
select pg_advisory_xact_lock(hashtextextended('operation-lease-sweep', 0));

-- LeaseOperations claims a batch of loop-driver operations for one runner pass:
-- fresh queued work (bounded by the per-org in-flight cap) and in-flight work
-- whose holder's lease expired. The new token is the fence every later mutation
-- must present. skip locked keeps concurrent sweeps from double-claiming a row.
-- Event-mode operations are never leased here. They advance through webhook
-- ingest, adaptive polls, and service calls, not a driven loop.
--
-- Fairness: queued work is ranked within its (org, mode) by age, and a row is
-- eligible only while the tenant's in-flight count plus its rank stays within
-- the cap, so one batch can never hand a single tenant more than its remaining
-- headroom. A queued row whose lease is still live counts as in flight: it was
-- claimed by a sweep and is about to run. The batch is then ordered by rank
-- before age, which interleaves tenants round-robin instead of draining the
-- oldest tenant's backlog first. Stalled running rows are recovered ahead of
-- new work and never count against the cap twice; they already hold a slot.
-- name: LeaseOperations :many
with inflight as (
  select c.org_id, c.mode, count(*)::int as n
  from operations c
  where sqlc.arg(org_cap)::int > 0
    and c.run_mode = 'loop'
    and (c.status in ('running', 'waiting_input', 'waiting_approval', 'paused')
      or (c.status = 'queued' and c.lease_expires_at >= sqlc.arg(now)))
  group by c.org_id, c.mode
),
candidates as (
  select o.id,
    case when o.status = 'running' then 0
      else row_number() over (partition by o.org_id, o.mode, o.status order by o.created_at, o.id)
    end as org_rank,
    coalesce(i.n, 0) as org_inflight,
    o.status
  from operations o
  left join inflight i on i.org_id = o.org_id and i.mode = o.mode
  where o.run_mode = 'loop'
    and o.status in ('queued', 'running')
    and (o.lease_expires_at is null or o.lease_expires_at < sqlc.arg(now))
)
update operations set
  lease_token = sqlc.arg(lease_token),
  lease_expires_at = sqlc.arg(lease_until),
  updated_at = now()
where id in (
  select o.id from operations o
  join candidates k on k.id = o.id
  where o.run_mode = 'loop'
    and o.status in ('queued', 'running')
    and (o.lease_expires_at is null or o.lease_expires_at < sqlc.arg(now))
    and (k.status = 'running'
      or sqlc.arg(org_cap)::int <= 0
      or k.org_inflight + k.org_rank <= sqlc.arg(org_cap)::int)
  order by k.org_rank, o.created_at, o.id
  limit sqlc.arg(batch_limit)
  for update of o skip locked
)
returning *;

-- LeasePollableOperations claims event-mode operations whose adaptive poll is
-- due, so the runner can reconcile them against the provider outside any
-- transaction. The lease fences the reconciliation write back.
-- name: LeasePollableOperations :many
update operations set
  lease_token = sqlc.arg(lease_token),
  lease_expires_at = sqlc.arg(lease_until),
  updated_at = now()
where id in (
  select o.id from operations o
  where o.run_mode = 'event' and o.status = 'running'
    and o.next_poll_at is not null and o.next_poll_at < sqlc.arg(now)
    and (o.lease_expires_at is null or o.lease_expires_at < sqlc.arg(now))
  order by o.next_poll_at
  limit sqlc.arg(batch_limit)
  for update skip locked
)
returning *;

-- RenewOperationLease extends a lease the caller still holds. Zero rows means
-- the fence is lost and the holder must stop mutating at once.
-- name: RenewOperationLease :execrows
update operations set
  lease_expires_at = $3,
  updated_at = now()
where id = $1 and lease_token = $2;

-- ParkOperationLease gives up the lease until a backstop time. The empty token
-- marks the operation as parked with no driver, which is what lets
-- WakeParkedOperation end the park early without racing a live holder.
-- name: ParkOperationLease :execrows
update operations set
  lease_token = '',
  lease_expires_at = $3,
  updated_at = now()
where id = $1 and lease_token = $2;

-- WakeParkedOperation makes a parked loop operation leasable now. A live
-- holder always has a token, so it is never touched.
-- name: WakeParkedOperation :execrows
update operations set
  lease_expires_at = null,
  updated_at = now()
where id = $1
  and run_mode = 'loop'
  and lease_token = ''
  and lease_expires_at is not null
  and status in ('queued', 'running');

-- UpdateOperation writes the full mutable projection. The store computes every
-- field under the row lock (fence check, validated transition, bumped
-- state_version, effect accounting); the claim-time identity and org scoping are
-- never rewritten here.
-- name: UpdateOperation :one
update operations set
  status = $2,
  phase = $3,
  error_code = $4,
  progress_summary = $5,
  facts = $6,
  outcome = $7,
  evidence_refs = $8,
  authority_version = $9,
  prohibitions = $10,
  max_spend_minor = $11,
  bounds = $12,
  effects_claimed = $13,
  effects_executed = $14,
  spend_reserved_minor = $15,
  spend_committed_minor = $16,
  state_version = $17,
  lease_token = $18,
  lease_expires_at = $19,
  next_poll_at = $20,
  cancel_requested_at = $21,
  pause_requested_at = $22,
  started_at = $23,
  finished_at = $24,
  updated_at = now()
where id = $1
returning *;

-- RequestOperationCancel stamps the cancel request exactly once; a terminal
-- operation is left untouched and returned. Both the model tool and the public
-- cancel endpoint land here, so cancellation never depends on a live runner.
-- name: RequestOperationCancel :one
update operations set
  cancel_requested_at = coalesce(cancel_requested_at, now()),
  updated_at = now()
where id = $1
  and status in ('queued', 'running', 'waiting_input', 'waiting_approval', 'paused')
returning *;

-- CancelOperationsByTask stamps a cancel request on every non-terminal operation
-- a task owns, returning their ids. Used when a task's run ends or its mandate is
-- revoked, so a loop driver stops before its next effect. Unfenced on purpose:
-- cancelling must not depend on a live runner holding the lease.
-- name: CancelOperationsByTask :many
update operations set
  cancel_requested_at = coalesce(cancel_requested_at, now()),
  updated_at = now()
where task_id = $1
  and status in ('queued', 'running', 'waiting_input', 'waiting_approval', 'paused')
returning id;

-- CancelChildOperations stamps a cancel request on every non-terminal child a
-- parent operation placed, returning their ids so a canceled parent (a hung-up call)
-- cascades the stop to the work it spawned. Unfenced, like CancelOperationsByTask:
-- cancelling must not depend on a live runner holding the child's lease.
-- name: CancelChildOperations :many
update operations set
  cancel_requested_at = coalesce(cancel_requested_at, now()),
  updated_at = now()
where parent_operation_id = $1
  and status in ('queued', 'running', 'waiting_input', 'waiting_approval', 'paused')
returning id;

-- RequestOperationPause stamps a pause request exactly once on a live operation.
-- name: RequestOperationPause :one
update operations set
  pause_requested_at = coalesce(pause_requested_at, now()),
  updated_at = now()
where id = $1
  and status in ('queued', 'running')
returning *;

-- ── operation_events ─────────────────────────────────────────────────────────

-- InsertOperationEvent appends the next event for an operation. seq is allocated
-- under the operation row lock the caller already holds, so max+1 is race-free.
-- A provider-sourced event with a source_id already seen for this operation is a
-- redelivery: the insert does nothing and returns no row, which the store reads
-- as "already ingested".
-- name: InsertOperationEvent :one
insert into operation_events (
  operation_id, seq, kind, data, authority_version, source_id, parent_wake
)
values (
  $1,
  (select coalesce(max(seq), 0) + 1 from operation_events where operation_id = $1),
  $2, $3, $4, $5, $6
)
on conflict (operation_id, source_id) where source_id is not null do nothing
returning *;

-- ListUndeliveredWakes returns parent-wake events that have not been routed to
-- their task, oldest first, with the owning operation's task and kind so the
-- delivery sweep can raise the task signal. Bounded per pass.
-- name: ListUndeliveredWakes :many
select e.operation_id, e.seq, e.kind, e.data, o.task_id, o.kind as operation_kind,
       o.org_id, o.mode, o.parent_operation_id
from operation_events e
join operations o on o.id = e.operation_id
where e.parent_wake and e.parent_wake_delivered_at is null
order by e.at
limit $1;

-- MarkOperationEventWakeDelivered stamps a parent wake as routed; the sweep stops
-- re-raising it. Idempotent: a row already stamped matches zero rows.
-- name: MarkOperationEventWakeDelivered :execrows
update operation_events set parent_wake_delivered_at = now()
where operation_id = $1 and seq = $2 and parent_wake_delivered_at is null;

-- ── operation_effects ────────────────────────────────────────────────────────

-- ClaimOperationEffect inserts one effect claimed before dispatch. effect_index
-- is allocated under the operation row lock, so it is race-free. Claiming is what
-- consumes budget; a stream of denials cannot dodge the cap.
-- name: ClaimOperationEffect :one
insert into operation_effects (
  operation_id, effect_index, kind, params, consequence, amount_minor,
  guard_verdict, guard_reason, need_id, authority_version, status
)
values (
  $1,
  (select coalesce(max(effect_index), 0) + 1 from operation_effects where operation_id = $1),
  $2, $3, $4, $5, $6, $7, $8, $9, $10
)
returning *;

-- name: GetOperationEffectForUpdate :one
select * from operation_effects
where operation_id = $1 and effect_index = $2 for update;

-- GetOperationEffect reads one effect by its index at any status, for a caller that
-- needs the settled row (a denied or resolved effect the reconciliation scan omits).
-- name: GetOperationEffect :one
select * from operation_effects
where operation_id = $1 and effect_index = $2;

-- GetOperationEffectByKey reads the effect a prior tool call recorded, so a
-- redelivered commitment webhook returns the verdict already decided.
-- name: GetOperationEffectByKey :one
select * from operation_effects
where operation_id = $1 and idempotency_key = $2;

-- InsertCommitEffect claims one commitment effect carrying its tool-call
-- idempotency key. effect_index is allocated under the operation row lock, and the
-- caller checks GetOperationEffectByKey first, so the key's unique index is a
-- backstop against a concurrent duplicate, not the primary dedupe path.
-- name: InsertCommitEffect :one
insert into operation_effects (
  operation_id, effect_index, kind, params, consequence, amount_minor,
  guard_verdict, guard_reason, need_id, authority_version, status, idempotency_key
)
values (
  $1,
  (select coalesce(max(effect_index), 0) + 1 from operation_effects where operation_id = $1),
  $2, $3, $4, $5, $6, $7, $8, $9, $10, $11
)
returning *;

-- UpdateOperationEffect advances one effect through its status graph. The store
-- computes the fields under the operation row lock, so an effect is authorized
-- once, dispatched once, and reconciled rather than re-dispatched.
-- name: UpdateOperationEffect :one
update operation_effects set
  status = $3,
  resolution = $4,
  guard_verdict = $5,
  guard_reason = $6,
  need_id = $7,
  detail = $8,
  error = $9,
  dispatching_at = $10,
  resolved_at = $11
where operation_id = $1 and effect_index = $2
returning *;

-- ListRecentOperationEffects returns an operation's newest effects, newest
-- first. A loop driver rebuilds its step history from these, so the history
-- survives a takeover by another runner.
-- name: ListRecentOperationEffects :many
select * from operation_effects
where operation_id = $1
order by effect_index desc
limit sqlc.arg(row_limit);

-- ListUnresolvedOperationEffects returns an operation's effects that are not yet
-- resolved, newest first, for reconciliation on takeover.
-- name: ListUnresolvedOperationEffects :many
select * from operation_effects
where operation_id = $1
  and status in ('claimed', 'authorized', 'dispatching', 'executed', 'indeterminate')
order by effect_index desc;

-- ── operation_commands ───────────────────────────────────────────────────────

-- EnqueueOperationCommand records a desired provider command. The id is
-- deterministic (op:kind:seq), so enqueuing the same command twice is a no-op: a
-- mutation that wants a stop-call can re-run after a crash without queuing a
-- second one. A fresh row comes back; a duplicate returns none, which the store
-- reads as "already enqueued".
-- name: EnqueueOperationCommand :one
insert into operation_commands (id, operation_id, kind, payload)
values ($1, $2, $3, $4)
on conflict (id) do nothing
returning *;

-- ClaimPendingOperationCommands leases a batch of pending commands for one
-- executor pass and bumps attempts, so a stuck command surfaces. skip locked lets
-- concurrent sweeps split the work without double-claiming a row; the command is
-- executed idempotently regardless, so a double-claim is still safe.
-- name: ClaimPendingOperationCommands :many
update operation_commands set attempts = attempts + 1, updated_at = now()
where id in (
  select id from operation_commands
  where status = 'pending'
  order by created_at
  limit $1
  for update skip locked
)
returning *;

-- MarkOperationCommandSent records a command the provider accepted.
-- name: MarkOperationCommandSent :exec
update operation_commands set status = 'sent', last_error = '', updated_at = now()
where id = $1;

-- MarkOperationCommandFailed records a failed attempt. The command stays pending
-- for another sweep until attempts reach the cap, then it is failed for good so a
-- permanently broken command cannot spin forever.
-- name: MarkOperationCommandFailed :exec
update operation_commands set
  status = case when attempts >= sqlc.arg(max_attempts)::int then 'failed' else 'pending' end,
  last_error = sqlc.arg(last_error),
  updated_at = now()
where id = $1;

-- SupersedePendingOperationCommands retires an operation's older pending commands
-- of a kind when a newer one replaces them: a fresh authority push obsoletes the
-- stale update-authority still waiting to send. The replacement's own id is kept.
-- name: SupersedePendingOperationCommands :exec
update operation_commands set status = 'superseded', updated_at = now()
where operation_id = $1 and kind = $2 and status = 'pending' and id <> $3;

-- ── mandate_usage ────────────────────────────────────────────────────────────

-- SeedMandateUsage lazily creates the mandate's usage row; a row already present
-- is left untouched. Called in the claim transaction before the counters move.
-- name: SeedMandateUsage :exec
insert into mandate_usage (mandate_id) values ($1)
on conflict (mandate_id) do nothing;

-- IncrementOpenOperations raises the fan-out counter only while it is below the
-- cap. Zero rows means the mandate is already at its open-operation cap, so the
-- claim must not proceed. Enforced at mandate scope, not per row, so concurrent
-- claims cannot each pass against a stale count.
-- name: IncrementOpenOperations :execrows
update mandate_usage set open_operations = open_operations + 1, updated_at = now()
where mandate_id = $1 and open_operations < sqlc.arg(cap)::int;

-- DecrementOpenOperations lowers the fan-out counter when an operation reaches a
-- terminal state, floored at zero so a double-release cannot go negative.
-- name: DecrementOpenOperations :exec
update mandate_usage set open_operations = greatest(open_operations - 1, 0), updated_at = now()
where mandate_id = $1;

-- ReserveMandateSpend raises the reservation only while committed + reserved plus
-- the new amount stays within the cap. Zero rows means insufficient remaining
-- authority for this effect. This is the single point where a mandate-wide spend
-- cap is enforced against concurrent effects.
-- name: ReserveMandateSpend :execrows
update mandate_usage set reserved_minor = reserved_minor + sqlc.arg(amount)::bigint, updated_at = now()
where mandate_id = $1
  and committed_minor + reserved_minor + sqlc.arg(amount)::bigint <= sqlc.arg(max_spend)::bigint;

-- ReleaseMandateSpend drops a reservation that will not be committed (a denied or
-- not-applied effect), floored at zero.
-- name: ReleaseMandateSpend :exec
update mandate_usage set
  reserved_minor = greatest(reserved_minor - sqlc.arg(amount)::bigint, 0),
  updated_at = now()
where mandate_id = $1;

-- CommitMandateSpend converts a reservation into committed spend on an
-- applied effect: reserved falls, committed rises by the same amount.
-- name: CommitMandateSpend :exec
update mandate_usage set
  reserved_minor = greatest(reserved_minor - sqlc.arg(amount)::bigint, 0),
  committed_minor = committed_minor + sqlc.arg(amount)::bigint,
  updated_at = now()
where mandate_id = $1;

-- GetMandateUsage reads the current counters, for the guard's spend view and
-- tests.
-- name: GetMandateUsage :one
select * from mandate_usage where mandate_id = $1;

-- ── operation_needs ──────────────────────────────────────────────────────────

-- CreateOperationNeed opens one pending ask an operation is blocked on. The
-- partial unique index (one pending per operation) makes a second concurrent open
-- fail rather than silently masking a lost ask.
-- name: CreateOperationNeed :one
insert into operation_needs (
  id, operation_id, kind, effect_index, question, fields, action_digest, expires_at
)
values ($1, $2, $3, $4, $5, $6, $7, $8)
returning *;

-- GetOperationNeed reads one need by id, for the answer path's digest check.
-- name: GetOperationNeed :one
select * from operation_needs where id = $1;

-- GetOperationNeedForUpdate locks a need row inside the answer/expire transaction
-- so a concurrent answer and expiry serialize on it.
-- name: GetOperationNeedForUpdate :one
select * from operation_needs where id = $1 for update;

-- ListPendingOperationNeeds returns an operation's pending needs (at most one, by
-- the partial unique index), for the parent's operation snapshot.
-- name: ListPendingOperationNeeds :many
select * from operation_needs where operation_id = $1 and status = 'pending'
order by requested_at;

-- ListOperationNeeds pages one operation's needs newest first for the public list
-- endpoint. The parent operation is scoped by the caller before this runs, so the
-- need rows (which carry no tenant of their own) are already tenant-bound.
-- ListOrgOperationNeeds pages the needs of one tenant's operations, newest
-- first, optionally narrowed to some statuses and to one mandate's operations.
-- name: ListOrgOperationNeeds :many
select sqlc.embed(n), o.mandate_id, b.id as browser_run_id from operation_needs n
join operations o on o.id = n.operation_id
left join browser_runs b on b.operation_id = o.execution_key
where o.org_id = sqlc.arg(org_id)
  and o.mode = sqlc.arg(mode)
  and (cardinality(sqlc.arg(statuses)::text[]) = 0 or n.status = any(sqlc.arg(statuses)::text[]))
  and (sqlc.arg(mandate_id)::text = '' or o.mandate_id = sqlc.arg(mandate_id)::text)
  and (
    sqlc.narg('after_requested')::timestamptz is null
    or (n.requested_at, n.id) < (
      sqlc.narg('after_requested')::timestamptz,
      sqlc.narg('after_id')::text
    )
  )
order by n.requested_at desc, n.id desc
limit sqlc.arg(page_limit);

-- name: ListOperationNeeds :many
select * from operation_needs
where operation_id = $1
  and (
    sqlc.narg('after_requested')::timestamptz is null
    or (requested_at, id) < (
      sqlc.narg('after_requested')::timestamptz,
      sqlc.narg('after_id')::text
    )
  )
order by requested_at desc, id desc
limit $2;

-- MarkOperationNeedAnswered records a decision on a pending need. Zero rows means
-- the need was already resolved (answered or expired) and the caller no-ops.
-- name: MarkOperationNeedAnswered :one
update operation_needs set status = 'answered', decision = $2, answered_at = $3
where id = $1 and status = 'pending'
returning *;

-- MarkOperationNeedExpired retires a pending need whose hold lapsed. Zero rows
-- means a concurrent answer won the race.
-- name: MarkOperationNeedExpired :one
update operation_needs set status = 'expired', answered_at = $2
where id = $1 and status = 'pending'
returning *;

-- MarkOperationNeedCanceled withdraws a pending need whose operation was
-- stopped. Zero rows means a concurrent answer or expiry won the race.
-- name: MarkOperationNeedCanceled :one
update operation_needs set status = 'canceled', answered_at = $2
where id = $1 and status = 'pending'
returning *;

-- ListExpiredPendingNeeds finds pending needs past their deadline, for the
-- runner's expiry sweep.
-- name: ListExpiredPendingNeeds :many
select * from operation_needs
where status = 'pending' and expires_at is not null and expires_at <= $1
order by expires_at
limit $2;

-- ── operation_need_inputs ────────────────────────────────────────────────────

-- InsertOperationNeedInput stores the encrypted one-shot answer to a need,
-- idempotent on the need id so a retried answer does not double-write.
-- name: InsertOperationNeedInput :exec
insert into operation_need_inputs (need_id, ciphertext)
values ($1, $2)
on conflict (need_id) do nothing;

-- GetOperationNeedInput reads the sealed one-shot answer with its operation's
-- tenant scope, so the caller opens the ciphertext under the right purpose. Read
-- exactly once, then deleted.
-- name: GetOperationNeedInput :one
select i.need_id, o.org_id, o.mode, i.ciphertext
from operation_need_inputs i
join operation_needs n on n.id = i.need_id
join operations o on o.id = n.operation_id
where i.need_id = $1;

-- DeleteOperationNeedInput removes the one-shot answer after it is consumed.
-- name: DeleteOperationNeedInput :exec
delete from operation_need_inputs where need_id = $1;

-- HasOperationNeedInput reports whether a sealed answer is still present.
-- name: HasOperationNeedInput :one
select exists (select 1 from operation_need_inputs where need_id = $1);
