-- Feedback on actions that ran without asking, and the eval cases that
-- feedback produces. A workspace's own rules are workspace_rules.

-- name: InsertAutonomyFeedback :one
insert into autonomy_feedback (id, org_id, mode, mandate_id, event_id, action, note, rule, amendment_id, created_by)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
on conflict (event_id, created_by) do nothing
returning *;

-- name: GetAutonomyFeedbackByEvent :one
select * from autonomy_feedback where event_id = $1 and created_by = $2;

-- name: InsertAutonomyEvalCase :exec
insert into autonomy_eval_cases (id, org_id, mode, feedback_id, kase)
values ($1, $2, $3, $4, $5)
on conflict (feedback_id) do nothing;

-- name: GetAutonomyEvalCaseByFeedback :one
select * from autonomy_eval_cases where feedback_id = $1;

-- name: SetAutonomyFeedbackAmendment :exec
update autonomy_feedback set amendment_id = $2 where id = $1 and amendment_id is null;

-- name: GetMandateEvent :one
select id, mandate_id, type, data from events
where id = $1 and org_id = $2 and mode = $3;

-- CleanApprovalGroups groups a workspace's recent decided approvals by action,
-- counterparty and value band, for "raise the limit?" suggestions. A clean
-- approval is approved as asked: not an input request. A group any person
-- rejected is never clean.
-- name: CleanApprovalGroups :many
with decided as (
  select a.action ->> 'capability' as action,
         case
           when cardinality(a.audience) = 0 then ''
           when position('@' in a.audience[1]) > 0 then lower(split_part(a.audience[1], '@', 2))
           else lower(a.audience[1])
         end as counterparty,
         case
           when (a.action -> 'arguments' ->> 'amount_minor') ~ '^[0-9]{1,15}(\.0+)?$'
             then (a.action -> 'arguments' ->> 'amount_minor')::numeric::bigint
         end as amount,
         a.status
  from approvals a
  where a.org_id = sqlc.arg('org_id') and a.mode = sqlc.arg('mode')
    and a.status in ('approved', 'rejected')
    and a.updated_at >= sqlc.arg('since')::timestamptz
    and (sqlc.narg('mandate_id')::text is null or a.mandate_id = sqlc.narg('mandate_id')::text)
    and coalesce(a.metadata ->> 'kind', '') <> 'input_request'
    and coalesce(a.metadata ->> 'input_fields', '') in ('', '[]', 'null')
), banded as (
  select action, counterparty, amount, status,
         case
           when amount is null then -1
           when amount < 10000 then 0
           when amount < 100000 then 1
           when amount < 1000000 then 2
           else 3
         end as band
  from decided
)
select action::text as action, counterparty::text as counterparty, band::int as band,
       count(*) filter (where status = 'approved')::bigint as approved,
       coalesce(max(amount) filter (where status = 'approved'), 0)::bigint as max_amount
from banded
where action is not null
group by action, counterparty, band
having count(*) filter (where status = 'approved') >= sqlc.arg('min_count')::bigint
   and count(*) filter (where status = 'rejected') = 0
order by approved desc, action, counterparty, band
limit 50;
