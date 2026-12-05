-- name: GetWorkspaceLimits :one
select org_id, currency, task_spend_maximum, monthly_spend_maximum,
 task_action_maximum, updated_at
from workspace_limits where org_id=$1;

-- name: PutWorkspaceLimits :one
insert into workspace_limits(org_id,currency,task_spend_maximum,monthly_spend_maximum,
 task_action_maximum,updated_by,updated_at)
values ($1,$2,$3,$4,$5,$6,now())
on conflict(org_id) do update set currency=excluded.currency,
 task_spend_maximum=excluded.task_spend_maximum,
 monthly_spend_maximum=excluded.monthly_spend_maximum,task_action_maximum=excluded.task_action_maximum,
 updated_by=excluded.updated_by,updated_at=now()
returning org_id, currency, task_spend_maximum, monthly_spend_maximum,
 task_action_maximum, updated_at;

-- GetMandateSpendCurrency reads the currency of the mandate's current spend
-- authority, or '' when it grants no spend.
-- name: GetMandateSpendCurrency :one
select coalesce(av.authority->'spend'->'maximum'->>'currency', '')::text as currency
from mandates m
 join mandate_authority_versions av on av.mandate_id = m.id and av.version = m.authority_version
where m.id = $1;

-- ReserveOrgMonthSpend raises the workspace's reservation for one month only
-- while committed + reserved plus the new amount stays within maximum. A null
-- maximum counts without limiting. Zero rows means the workspace's monthly
-- limit has no room for this effect.
-- name: ReserveOrgMonthSpend :execrows
insert into org_month_spend as s (org_id, mode, month, currency, reserved_minor)
select sqlc.arg(org_id)::text, sqlc.arg(mode)::text, sqlc.arg(month)::date, sqlc.arg(currency)::text, sqlc.arg(amount)::bigint
where sqlc.narg(maximum)::bigint is null or sqlc.arg(amount)::bigint <= sqlc.narg(maximum)::bigint
on conflict (org_id, mode, month, currency) do update
 set reserved_minor = s.reserved_minor + excluded.reserved_minor, updated_at = now()
 where sqlc.narg(maximum)::bigint is null
  or s.committed_minor + s.reserved_minor + excluded.reserved_minor <= sqlc.narg(maximum)::bigint;

-- ReleaseOrgMonthSpend drops a reservation that will not be committed, floored
-- at zero.
-- name: ReleaseOrgMonthSpend :exec
update org_month_spend set
 reserved_minor = greatest(reserved_minor - sqlc.arg(amount)::bigint, 0), updated_at = now()
where org_id = $1 and mode = $2 and month = $3 and currency = $4;

-- CommitOrgMonthSpend converts a reservation into committed spend.
-- name: CommitOrgMonthSpend :exec
update org_month_spend set
 reserved_minor = greatest(reserved_minor - sqlc.arg(amount)::bigint, 0),
 committed_minor = committed_minor + sqlc.arg(amount)::bigint,
 updated_at = now()
where org_id = $1 and mode = $2 and month = $3 and currency = $4;

-- name: GetOrgMonthSpend :one
select coalesce(sum(committed_minor + reserved_minor), 0)::bigint as spend
from org_month_spend
where org_id = $1 and mode = $2 and month = $3 and currency = $4;

-- StampEffectSpendMonth records which org_month_spend row an effect's
-- reservation was counted under.
-- name: StampEffectSpendMonth :exec
update operation_effects set spend_month = $3, spend_currency = $4
where operation_id = $1 and effect_index = $2;
