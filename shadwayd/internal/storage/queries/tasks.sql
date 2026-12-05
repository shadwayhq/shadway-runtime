-- name: UpsertTask :exec
insert into tasks (task_id, mandate_id, org_id, mode, run, state, runtime_status)
values ($1, $2, $3, $4, $5, $6, $7)
on conflict (task_id) do update
set state = excluded.state, runtime_status = excluded.runtime_status, updated_at = now();

-- name: GetTask :one
select * from tasks where task_id = $1;

-- GetTaskScope returns the tenant scope a ledger entry inherits from its task,
-- so the append path can fill org_id and mode from the task rather than the
-- runtime's Entry, which does not carry them.
-- name: GetTaskScope :one
select org_id, mode, mandate_id from tasks where task_id = $1;

-- name: GetTaskState :one
select state from tasks where task_id = $1;

-- GetTaskControl returns the out-of-band command state the runtime's Controller
-- reads at the top of each wake: whether a pause was requested, and the mandate's
-- status (a canceled mandate is terminal). It joins the task to its mandate — the
-- row a pause or cancel command writes.
-- name: GetTaskControl :one
select m.status, m.pause_requested,
 exists(select 1 from billing_accounts b where b.org_id=m.org_id
 and m.mode='live' and b.usage_blocked) as billing_blocked
from tasks t join mandates m on m.id = t.mandate_id
where t.task_id = $1;

-- GetTaskModel returns the qualified model id the task plans against, read from the
-- agent revision the mandate PINNED at creation — not the agent's current model — so
-- a running task keeps planning against the model it was issued with even after the
-- agent's head advances.
-- name: GetTaskModel :one
select ar.model
from tasks t
  join mandates m on m.id = t.mandate_id
  join agent_revisions ar on ar.id = m.agent_revision_id
where t.task_id = $1;

-- GetTaskCapabilityTools returns the capability tools the task may propose, from the
-- capability revisions the mandate PINNED — each pinned revision joined to its
-- capability head for the action name. A running task's tools are therefore the ones
-- it was created with, not whatever the catalog holds today. Ordered by name so the
-- tool list a wake presents to the model is stable under replay.
-- name: GetTaskCapabilityTools :many
select c.name, r.description, r.input_schema, r.effect,
  r.consequence, r.impacts, r.material_amount_minor,
  (r.graph_hash is not null and r.kind = 'action')::boolean as runs_as_operation
from tasks t
  join mandates m on m.id = t.mandate_id
  join capability_revisions r on r.id = any(m.capability_revision_ids)
  join capabilities c on c.id = r.capability_id
where t.task_id = $1
order by c.name;

-- GetTaskAgentCapabilityConfig returns the per-capability configuration the
-- task's mandate PINNED (the agent revision's copy, not the mutable head), plus
-- the agent id — what the browser runner resolves its reasoning model from.
-- name: GetTaskAgentCapabilityConfig :one
select m.agent_id, ar.capability_config
from tasks t
  join mandates m on m.id = t.mandate_id
  join agent_revisions ar on ar.id = m.agent_revision_id
where t.task_id = $1;

-- name: SaveTaskState :exec
update tasks set state = $2, updated_at = now() where task_id = $1;

-- name: SaveJobProgress :exec
-- Keyed by the task's mandate, so a reopened run updates the same row. The
-- digest guard skips the write when nothing a person would see changed.
insert into job_progress (mandate_id, org_id, mode, items_total, items_done, items_blocked,
                          active_title, blocked_reason, items, digest)
select t.mandate_id, t.org_id, t.mode, sqlc.arg(items_total), sqlc.arg(items_done), sqlc.arg(items_blocked),
       sqlc.narg(active_title), sqlc.narg(blocked_reason), sqlc.arg(items), sqlc.arg(digest)
from tasks t where t.task_id = sqlc.arg(task_id)
on conflict (mandate_id) do update set
  items_total = excluded.items_total, items_done = excluded.items_done,
  items_blocked = excluded.items_blocked, active_title = excluded.active_title,
  blocked_reason = excluded.blocked_reason, items = excluded.items,
  digest = excluded.digest, updated_at = now()
where job_progress.digest <> excluded.digest;

-- name: GetJobProgress :one
select * from job_progress where mandate_id = $1 and org_id = $2 and mode = $3;
