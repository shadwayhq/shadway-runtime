-- Admission-control state. Mandate authority stays in the gateway; these queries
-- back the platform's own rate, capacity, reservation, and wait bookkeeping. The
-- capacity acquire is the one to read closely: it is a strict semaphore, gated by
-- a conditional update under the row lock, not a count-under-cap read.

-- ── policy ───────────────────────────────────────────────────────────────────

-- LoadCurrentPolicy returns the current effective policy snapshot for an org and
-- mode: the whole layered document plus its epoch and revision id. The resolver
-- compiles this and caches it. No row means no configured policy, so platform
-- defaults apply.
-- name: LoadCurrentPolicy :one
select r.policy_id, r.epoch, r.document
from admission_policy_current c
join admission_policy_revisions r on r.policy_id = c.policy_id
where c.org_id = $1 and c.mode = $2;

-- GetCurrentPolicyEpoch returns just the current epoch for an org and mode, read
-- inside the admission transaction to confirm a cached policy is still current
-- before a decision binds. No row means no configured policy (epoch 0 by
-- convention at the call site).
-- name: GetCurrentPolicyEpoch :one
select epoch, policy_id from admission_policy_current
where org_id = $1 and mode = $2;

-- InsertPolicyRevision appends one immutable policy snapshot. Identical
-- re-publishes are recognized by canonical_hash at the call site, so this only
-- runs for a genuine change.
-- name: InsertPolicyRevision :one
insert into admission_policy_revisions
  (policy_id, org_id, mode, epoch, document, canonical_hash, actor, reason)
values ($1, $2, $3, $4, $5, $6, $7, $8)
returning *;

-- SetCurrentPolicy points an org and mode at a revision, advancing the current
-- epoch. Upserts the single pointer row.
-- name: SetCurrentPolicy :exec
insert into admission_policy_current (org_id, mode, epoch, policy_id)
values ($1, $2, $3, $4)
on conflict (org_id, mode)
do update set epoch = excluded.epoch, policy_id = excluded.policy_id, updated_at = now();

-- ── rate state ───────────────────────────────────────────────────────────────

-- LockRateState reads and locks the GCRA arrival time for one (rule, scope). The
-- caller holds the lock for the rest of the admission transaction, then writes
-- back with UpsertRateState on an allow. No row is an empty bucket.
-- name: LockRateState :one
select tat from admission_rate_state
where rule_id = $1 and scope_kind = $2 and scope_id = $3
for update;

-- UpsertRateState stores the advanced arrival time after a conforming arrival.
-- name: UpsertRateState :exec
insert into admission_rate_state (rule_id, scope_kind, scope_id, tat)
values ($1, $2, $3, $4)
on conflict (rule_id, scope_kind, scope_id)
do update set tat = excluded.tat, updated_at = now();

-- ── capacity (strict semaphore) ──────────────────────────────────────────────

-- AcquireCapacity raises occupancy only while it stays under the cap, in one
-- statement that both seeds the row and gates the increment under the row lock.
-- The insert path (first ever acquire) goes 0 to 1, always within a cap of at
-- least one; the conflict path increments only while in_use < cap. Zero rows
-- returned is the "at cap" signal, so the caller defers. A cap of zero is "allow
-- none" and is turned into a Deny upstream, never reaching here.
-- name: AcquireCapacity :one
insert into admission_capacity (rule_id, scope_kind, scope_id, in_use)
values ($1, $2, $3, 1)
on conflict (rule_id, scope_kind, scope_id)
do update set in_use = admission_capacity.in_use + 1, updated_at = now()
where admission_capacity.in_use < sqlc.arg(cap)::int
returning in_use;

-- ReleaseCapacity lowers occupancy under the row lock, floored at zero so a
-- double release cannot go negative.
-- name: ReleaseCapacity :exec
update admission_capacity set in_use = greatest(in_use - 1, 0), updated_at = now()
where rule_id = $1 and scope_kind = $2 and scope_id = $3;

-- ── leases ───────────────────────────────────────────────────────────────────

-- GetLeaseByHolder finds an existing lease a holder already owns on a scope, so a
-- re-acquire (a replay) returns the same lease instead of counting twice.
-- name: GetLeaseByHolder :one
select * from admission_leases
where rule_id = $1 and scope_kind = $2 and scope_id = $3 and holder = $4;

-- InsertLease records a new lease after its capacity slot was acquired. The
-- unique (scope, holder) makes a concurrent duplicate a no-op the caller detects.
-- name: InsertLease :one
insert into admission_leases (lease_id, rule_id, scope_kind, scope_id, holder, class, expires_at)
values ($1, $2, $3, $4, $5, $6, $7)
on conflict (rule_id, scope_kind, scope_id, holder) do nothing
returning *;

-- HeartbeatLease extends a live lease's TTL so a long but healthy holder is not
-- reaped out from under itself.
-- name: HeartbeatLease :execrows
update admission_leases set expires_at = greatest(expires_at, $2) where lease_id = $1;

-- DeleteLease releases a lease. The caller decrements capacity in the same
-- transaction.
-- name: DeleteLease :one
delete from admission_leases where lease_id = $1
returning rule_id, scope_kind, scope_id;

-- ListExpiredLeases finds leases whose holder died without releasing, for the
-- reaper. It releases each under the capacity row lock, restoring capacity.
-- name: ListExpiredLeases :many
select lease_id, rule_id, scope_kind, scope_id from admission_leases
where expires_at < $1
order by expires_at
limit $2;

-- ListLeasesByHolderClass finds the leases one holder took of a given class, so a
-- caller can release them at the moment the class says: a request-class lease when
-- the provider call returns, rather than waiting for the TTL reaper.
-- name: ListLeasesByHolderClass :many
select lease_id, rule_id, scope_kind, scope_id from admission_leases
where holder = $1 and class = $2;

-- ── reservations ─────────────────────────────────────────────────────────────

-- InsertReservation records that one operation charged one rule at one scope.
-- ON CONFLICT DO NOTHING makes a replay a no-op, so an already-admitted operation
-- never charges a second time. Zero rows means the charge was already recorded.
-- name: InsertReservation :execrows
insert into admission_reservations (operation_id, rule_id, scope_kind, scope_id, units)
values ($1, $2, $3, $4, $5)
on conflict (operation_id, rule_id, scope_kind, scope_id) do nothing;

-- CountReservationsForOperation reports whether an operation already has any
-- recorded charge, so a replay can short-circuit to Allow without re-charging.
-- name: CountReservationsForOperation :one
select count(*)::bigint from admission_reservations where operation_id = $1;

-- ── waits ────────────────────────────────────────────────────────────────────

-- UpsertWait records or refreshes the wait for a deferred operation. It stores no
-- verdict: only Allow and Deny are durable, and a Defer must stay re-evaluable, so
-- this holds just the metadata needed to wake and re-admit the same operation.
-- name: UpsertWait :exec
insert into admission_waits
  (operation_id, workflow_id, org_id, mode, rule_id, scope_kind, scope_id, resource, retry_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
on conflict (operation_id)
do update set workflow_id = excluded.workflow_id, rule_id = excluded.rule_id,
  scope_kind = excluded.scope_kind, scope_id = excluded.scope_id,
  resource = excluded.resource, retry_at = excluded.retry_at;

-- DeleteWait clears a wait when its operation resumes.
-- name: DeleteWait :exec
delete from admission_waits where operation_id = $1;

-- ListWaitsByScope finds the operations parked on one freed (rule, scope), so a
-- capacity or policy change can wake exactly those and no others.
-- name: ListWaitsByScope :many
select operation_id, workflow_id from admission_waits
where rule_id = $1 and scope_kind = $2 and scope_id = $3;

-- ListDueWaits finds waits whose timeout has arrived, the durable fallback that
-- resumes a parked operation even if its wake notification was lost.
-- name: ListDueWaits :many
select operation_id, workflow_id from admission_waits
where retry_at <= $1
order by retry_at
limit $2;

-- DeleteExpiredLease rechecks expiry under the row lock so a heartbeat after
-- the reaper's scan cannot free a renewed holder's capacity.
-- name: DeleteExpiredLease :one
delete from admission_leases where lease_id=$1 and expires_at<$2
returning rule_id,scope_kind,scope_id;
