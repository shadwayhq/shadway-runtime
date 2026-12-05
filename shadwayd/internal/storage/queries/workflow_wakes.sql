-- EnqueueWorkflowWake records one wake for a worker to deliver. A repeat of the
-- same (workflow, topic, idempotency key) is absorbed, first payload wins, as
-- DBOS itself would absorb it.
-- name: EnqueueWorkflowWake :exec
insert into workflow_wakes (workflow_id, topic, idempotency_key, payload)
values ($1, $2, $3, $4)
on conflict (workflow_id, topic, idempotency_key) do nothing;

-- ClaimDueWorkflowWakes locks up to batch_limit due wakes for one delivery
-- pass. skip locked lets several workers drain concurrently without handing
-- two of them the same row.
-- name: ClaimDueWorkflowWakes :many
select id, workflow_id, topic, idempotency_key, payload, attempts
from workflow_wakes
where next_attempt_at <= sqlc.arg(now)
order by id
limit sqlc.arg(batch_limit)
for update skip locked;

-- DeleteWorkflowWake removes a wake DBOS has accepted.
-- name: DeleteWorkflowWake :exec
delete from workflow_wakes where id = $1;

-- DeferWorkflowWake records a failed delivery and when to try again.
-- name: DeferWorkflowWake :exec
update workflow_wakes
set attempts = attempts + 1, next_attempt_at = sqlc.arg(next_attempt_at), last_error = sqlc.arg(last_error)
where id = sqlc.arg(id);

-- Notify sends one NOTIFY. Channel names are internal constants; payloads are
-- ids or small JSON documents under Postgres's 8000-byte limit.
-- name: Notify :exec
select pg_notify(sqlc.arg(channel)::text, sqlc.arg(payload)::text);
