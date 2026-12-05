-- operation_invocations records the actions a live operation invokes mid-flight
-- and drives them as a durable, leased work queue. (operation_id,
-- provider_tool_call_id) is the at-most-once key: the claim returns the surviving
-- row so the caller can compare the payload digest and catch a replay that
-- carries a different payload.

-- ClaimOperationInvocation inserts the invocation when its (operation, tool-call)
-- pair is absent and returns the surviving row either way, plus whether this call
-- inserted it. A redelivered tool call gets the recorded row back and starts no
-- second action; the caller compares params_digest to catch an integrity failure.
-- name: ClaimOperationInvocation :one
insert into operation_invocations (
  id, operation_id, org_id, mode, provider_tool_call_id,
  action_name, params, params_digest, continuation, use
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
on conflict (operation_id, provider_tool_call_id)
  do update set id = operation_invocations.id
returning *, (xmax = 0) as inserted;

-- name: GetOperationInvocation :one
select * from operation_invocations where id = $1;

-- name: GetOperationInvocationForUpdate :one
select * from operation_invocations where id = $1 for update;

-- name: GetOperationInvocationByToolCall :one
select * from operation_invocations
where operation_id = $1 and provider_tool_call_id = $2;

-- LeaseOperationInvocations claims a batch of runnable invocations for one worker:
-- fresh queued items whose retry clock is due, and running items whose lease
-- lapsed (a crashed worker). It stamps the lease, moves them to running, records
-- the first start, and counts the attempt. skip locked keeps concurrent sweeps
-- from double-claiming a row.
-- name: LeaseOperationInvocations :many
update operation_invocations set
  lease_token = sqlc.arg(lease_token),
  lease_expires_at = sqlc.arg(lease_until),
  status = 'running',
  started_at = coalesce(started_at, sqlc.arg(now)),
  attempts = attempts + 1
where id in (
  select i.id from operation_invocations i
  where (i.status = 'queued'
          and (i.next_attempt_at is null or i.next_attempt_at <= sqlc.arg(now)))
     or (i.status = 'running'
          and (i.lease_expires_at is null or i.lease_expires_at < sqlc.arg(now)))
  order by i.next_attempt_at nulls first, i.created_at
  limit sqlc.arg(batch_limit)
  for update skip locked
)
returning *;

-- RenewOperationInvocationLease extends the running lease without counting a new
-- attempt, so a long dispatch keeps ownership. A lost lease (token no longer
-- matches) affects no row, which the worker reads as a takeover.
-- name: RenewOperationInvocationLease :execrows
update operation_invocations set lease_expires_at = sqlc.arg(lease_until)
where id = sqlc.arg(id) and lease_token = sqlc.arg(lease_token) and status = 'running';

-- CompleteOperationInvocation records a finished inline action: its result, the
-- output labels the projector will gate, and the effect it authorized. Only a
-- running item this worker still leases advances.
-- name: CompleteOperationInvocation :one
update operation_invocations set
  status = 'completed',
  result = sqlc.arg(result),
  result_labels = sqlc.arg(result_labels),
  effect_index = sqlc.arg(effect_index),
  error_code = '',
  lease_token = '',
  lease_expires_at = null,
  finished_at = sqlc.arg(now)
where id = sqlc.arg(id) and lease_token = sqlc.arg(lease_token) and status = 'running'
returning *;

-- WaitOperationInvocation parks an invocation on a need or a child operation while
-- the driving session stays live. It releases the lease (nothing to drive until
-- the wait resolves) and records what it waits on.
-- name: WaitOperationInvocation :one
update operation_invocations set
  status = 'waiting',
  wait_phase = sqlc.arg(wait_phase),
  effect_index = sqlc.arg(effect_index),
  need_id = sqlc.arg(need_id),
  child_operation_id = sqlc.arg(child_operation_id),
  lease_token = '',
  lease_expires_at = null
where id = sqlc.arg(id) and lease_token = sqlc.arg(lease_token) and status = 'running'
returning *;

-- WaitInvocationOnChild parks a running invocation on the child operation it just
-- placed and reclassifies it as post-call-ok: a started durable operation is real
-- work in flight, so it outlives the call that spawned it rather than being canceled
-- when the session ends. It releases the lease and is fenced on the running lease.
-- name: WaitInvocationOnChild :one
update operation_invocations set
  status = 'waiting',
  wait_phase = 'child',
  continuation = 'post_call_ok',
  child_operation_id = sqlc.arg(child_operation_id),
  lease_token = '',
  lease_expires_at = null
where id = sqlc.arg(id) and lease_token = sqlc.arg(lease_token) and status = 'running'
returning *;

-- ResumeOperationInvocation moves a waiting invocation back to queued so the runner
-- re-leases it, after its need was answered or its child settled. next_attempt_at
-- is cleared so it is claimed on the next sweep.
-- name: ResumeOperationInvocation :one
update operation_invocations set
  status = 'queued',
  next_attempt_at = null
where id = $1 and status = 'waiting'
returning *;

-- RescheduleOperationInvocation returns a running item to the queue for a later
-- retry after a transient failure, backing off to next_attempt_at and recording
-- the last error. attempts was already counted at lease time.
-- name: RescheduleOperationInvocation :one
update operation_invocations set
  status = 'queued',
  error_code = sqlc.arg(error_code),
  next_attempt_at = sqlc.arg(next_attempt_at),
  lease_token = '',
  lease_expires_at = null
where id = sqlc.arg(id) and lease_token = sqlc.arg(lease_token) and status = 'running'
returning *;

-- FailOperationInvocation records a terminal failure with its code, unfenced by a
-- lease. It is the administrative path: an ingress that rejects a claim before any
-- worker leases it (still queued), or a cancel of open work. The settle path uses
-- the lease-fenced SettleOperationInvocationFailed instead. A denied verdict passes
-- status 'denied'; everything else 'failed'.
-- name: FailOperationInvocation :one
update operation_invocations set
  status = sqlc.arg(status),
  error_code = sqlc.arg(error_code),
  lease_token = '',
  lease_expires_at = null,
  finished_at = sqlc.arg(now)
where id = sqlc.arg(id)
returning *;

-- SettleOperationInvocationFailed is the lease-fenced terminal fail the runner uses
-- while it holds the lease: a guard denial after compile, an integrity failure, or
-- an exhausted retry. Fencing on the running lease keeps one execution owner, so a
-- worker whose lease was taken over cannot settle an invocation the new owner is
-- running.
-- name: SettleOperationInvocationFailed :one
update operation_invocations set
  status = sqlc.arg(status),
  error_code = sqlc.arg(error_code),
  lease_token = '',
  lease_expires_at = null,
  finished_at = sqlc.arg(now)
where id = sqlc.arg(id) and lease_token = sqlc.arg(lease_token) and status = 'running'
returning *;

-- SetOperationInvocationChild links an invocation to the child operation it placed,
-- so the child's terminal wake can be folded back into the exact invocation.
-- name: SetOperationInvocationChild :exec
update operation_invocations set child_operation_id = $2 where id = $1;

-- SettleInvocationFromChild folds a settled child operation's outcome into the
-- invocation waiting on it: it moves the invocation to its terminal status and
-- records the outcome the parent driver delivers into the live session. It is
-- unfenced by a lease because a waiting invocation holds none, and it matches only
-- an invocation still waiting on a child, so a redelivered child wake folds once.
-- name: SettleInvocationFromChild :one
update operation_invocations set
  status = sqlc.arg(status),
  result = sqlc.arg(result),
  result_labels = sqlc.arg(result_labels),
  error_code = sqlc.arg(error_code),
  lease_token = '',
  lease_expires_at = null,
  finished_at = sqlc.arg(now)
where id = sqlc.arg(id) and status = 'waiting' and wait_phase = 'child'
returning *;

-- CancelOpenOperationInvocations cancels an operation's still-open invocations of a
-- given continuation class, returning the child operation ids among them so the
-- caller can cascade the cancel to the children they placed. When a call ends, its
-- live-only invocations (a lookup, a request for input) are canceled this way, while
-- post-call-ok work is left to finish.
-- name: CancelOpenOperationInvocations :many
update operation_invocations set
  status = 'canceled',
  error_code = sqlc.arg(error_code),
  lease_token = '',
  lease_expires_at = null,
  finished_at = sqlc.arg(now)
where operation_id = sqlc.arg(operation_id)
  and continuation = sqlc.arg(continuation)
  and status in ('queued', 'running', 'waiting')
returning child_operation_id;

-- CountOpenChildInvocations counts an operation's open invocations that placed or
-- are waiting on a child operation, for the per-operation child fan-out cap and the
-- call-ended decision to wait rather than settle.
-- name: CountOpenChildInvocations :one
select count(*) from operation_invocations
where operation_id = $1
  and continuation = 'post_call_ok'
  and status in ('queued', 'running', 'waiting');

-- ListOpenOperationInvocations returns an operation's unfinished invocations, for
-- the per-operation in-flight cap and for deciding, when a session ends, which
-- invocations to cancel (live_only) and which to let finish (post_call_ok).
-- name: ListOpenOperationInvocations :many
select * from operation_invocations
where operation_id = $1 and status in ('queued', 'running', 'waiting')
order by created_at;

-- ListOperationInvocations pages all of one operation's invocations newest first
-- for the public list endpoint. The parent operation is scoped by the caller
-- before this runs. The keyset over (created_at, id) makes the cursor stable.
-- name: ListOperationInvocations :many
select * from operation_invocations
where operation_id = $1
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (
      sqlc.narg('after_created')::timestamptz,
      sqlc.narg('after_id')::text
    )
  )
order by created_at desc, id desc
limit $2;

-- CountOpenOperationInvocations counts an operation's unfinished invocations for
-- the per-operation fan-out cap.
-- name: CountOpenOperationInvocations :one
select count(*) from operation_invocations
where operation_id = $1 and status in ('queued', 'running', 'waiting');

-- GetOperationInvocationByChild resolves a settled child operation back to the
-- invocation that placed it, for the child-settled fold.
-- name: GetOperationInvocationByChild :one
select * from operation_invocations where child_operation_id = $1;

-- GetOperationInvocationByNeed resolves an answered need back to the invocation
-- parked on it, so a resolved approval or input can resume the exact invocation.
-- name: GetOperationInvocationByNeed :one
select * from operation_invocations where need_id = $1;

-- ClaimInvocationDelivery is the write-once compare-and-set that arbitrates which
-- path delivers a terminal invocation's result to the live call. It sets
-- delivered_at only when it is still null and returns the row on success; a caller
-- that affects no row lost the claim and must not deliver.
-- name: ClaimInvocationDelivery :one
update operation_invocations set delivered_at = sqlc.arg(delivered_at)
where id = sqlc.arg(id) and delivered_at is null
returning *;

-- ReleaseInvocationDelivery gives up a delivery claim whose push into the call
-- failed, so a retry (or the recovery scan) delivers it again. It clears only the
-- claim this caller made, matched by its timestamp, never one another path holds.
-- name: ReleaseInvocationDelivery :exec
update operation_invocations set delivered_at = null
where id = sqlc.arg(id) and delivered_at = sqlc.arg(delivered_at);

-- ListTerminalUndeliveredInvocations is the recovery scan: terminal invocations
-- whose delivery was never claimed, oldest first. It backstops a delivery command
-- that a crash dropped between settling the invocation and enqueuing its delivery.
-- name: ListTerminalUndeliveredInvocations :many
select * from operation_invocations
where delivered_at is null
  and status in ('completed', 'failed', 'denied', 'indeterminate')
order by finished_at
limit sqlc.arg(batch_limit);

-- SetInvocationReleased records the declassified fact a delivery path cleared for the
-- live call (or null with a reason when it blocked), so a redelivery returns the same
-- outcome instead of deriving it again.
-- name: SetInvocationReleased :exec
update operation_invocations set released = sqlc.arg(released), release_reason = sqlc.arg(release_reason)
where id = sqlc.arg(id);

-- RecordReleaseDecision appends one declassification decision to the audit trail.
-- name: RecordReleaseDecision :exec
insert into release_decisions (
  id, org_id, task_id, operation_id, invocation_id, capability, sink, destination,
  purpose, question, expect, source_labels, outcome, tier, reason, fact
) values (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16
);
