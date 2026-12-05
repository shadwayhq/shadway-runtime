-- GetTaskApprovalScope resolves the tenant and mandate a runtime notification
-- inherits from its task. The notification itself never supplies tenant scope.
-- name: GetTaskApprovalScope :one
select t.org_id, t.mode, t.mandate_id, m.status as mandate_status
from tasks t
  join mandates m on m.id = t.mandate_id
where t.task_id = $1;

-- name: InsertApproval :one
insert into approvals (
  id, org_id, mode, mandate_id, question, action, workflow_id, resume_topic,
  requested_at, expires_at, metadata, notification_key, action_digest, audience,
  kind, prompt
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, sqlc.arg('audience')::text[],
  sqlc.arg('kind'), sqlc.narg('prompt'))
on conflict (notification_key) do nothing
returning *;

-- name: GetApprovalByNotificationKey :one
select * from approvals where notification_key = $1;

-- name: LockApprovalByNotificationKey :one
select * from approvals where notification_key = $1 for update;

-- SetMandateCurrentApproval projects the approval request into the mandate head.
-- The paired mandate.approval_requested event is appended in the same transaction.
-- name: SetMandateCurrentApproval :execrows
update mandates
set status = 'needs_approval', current_approval_id = $2,
    current_summary = $3, waiting_on = 'a person''s approval', updated_at = $4
where id = $1 and status not in ('completed', 'failed', 'expired', 'canceled');

-- name: GetApproval :one
select * from approvals where id = $1 and org_id = $2 and mode = $3;

-- ListApprovals pages a workspace's approvals newest first. A pending
-- decision whose job already ended is left out: nobody can act on it, and the
-- expiry sweep closes it as canceled.
-- name: ListApprovals :many
select * from approvals a
where a.org_id = $1 and a.mode = $2
  and (cardinality(sqlc.arg('statuses')::text[]) = 0 or a.status = any(sqlc.arg('statuses')::text[]))
  and (cardinality(sqlc.arg('kinds')::text[]) = 0 or a.kind = any(sqlc.arg('kinds')::text[]))
  and (sqlc.narg('mandate_id')::text is null or a.mandate_id = sqlc.narg('mandate_id')::text)
  and (a.kind <> 'decision' or a.status <> 'pending' or exists (
    select 1 from mandates m where m.id = a.mandate_id
      and m.status not in ('completed', 'failed', 'expired', 'canceled')))
  and (
    sqlc.narg('after_requested')::timestamptz is null
    or (a.requested_at, a.id) < (
      sqlc.narg('after_requested')::timestamptz,
      sqlc.narg('after_id')::text
    )
  )
order by a.requested_at desc, a.id desc
limit $3;

-- LockApprovalForResolution serializes approve/reject commands and reads the
-- mandate status needed to refuse answers for terminated work.
-- name: LockApprovalForResolution :one
select a.*, m.status as mandate_status
from approvals a
  join mandates m on m.id = a.mandate_id
where a.id = $1 and a.org_id = $2 and a.mode = $3
for update of a, m;

-- name: ResolveApproval :one
update approvals
set status = $2, decision = $3, updated_at = $4, answer = sqlc.narg('answer')
where id = $1 and status = 'pending'
returning *;

-- CountOpenDecisions counts a mandate's unanswered decisions, for the cap on
-- how many questions one job may have open at once.
-- name: CountOpenDecisions :one
select count(*) from approvals
where mandate_id = $1 and status = 'pending' and kind = 'decision';

-- ListDueDecisions locks pending decisions past their deadline for the expiry
-- sweep. Nothing waits on a decision, so no workflow timeout closes it.
-- name: ListDueDecisions :many
select a.id, m.status as mandate_status
from approvals a
  join mandates m on m.id = a.mandate_id
where a.status = 'pending' and a.kind = 'decision' and a.expires_at <= sqlc.arg('now')
order by a.expires_at
limit sqlc.arg('batch_limit')
for update of a skip locked;

-- name: InsertApprovalInput :exec
insert into approval_inputs (approval_id, ciphertext, expires_at)
values ($1, $2, $3)
on conflict (approval_id) do nothing;

-- name: GetApprovalInput :one
select i.approval_id, a.org_id, a.mode, i.ciphertext, i.expires_at
from approval_inputs i
  join approvals a on a.id = i.approval_id
where i.approval_id = $1;

-- name: DeleteApprovalInput :exec
delete from approval_inputs where approval_id = $1;

-- name: HasApprovalInput :one
select exists(select 1 from approval_inputs where approval_id = $1);

-- name: MarkApprovalWakeDelivered :exec
update approvals
set wake_delivered_at = $2, updated_at = $2
where id = $1 and wake_delivered_at is null;

-- CountPendingApprovals counts what waits on a person, by kind, with the same
-- exclusion as ListApprovals. The partial pending index serves it.
-- name: CountPendingApprovals :many
select a.kind, count(*)::int as n
from approvals a
where a.org_id = $1 and a.mode = $2 and a.status = 'pending'
  and (a.kind <> 'decision' or exists (
    select 1 from mandates m where m.id = a.mandate_id
      and m.status not in ('completed', 'failed', 'expired', 'canceled')))
group by a.kind;

-- MandateTitles returns the short name each job was started with, or its
-- objective when it has none.
-- name: MandateTitles :many
select id, coalesce(nullif(metadata->>'title', ''), objective)::text as title
from mandates
where id = any(sqlc.arg('ids')::text[]);
