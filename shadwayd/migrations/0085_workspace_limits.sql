-- A workspace's default limits, applied to every mandate the API creates,
-- configures or amends. No row means no workspace limits: nulls, an empty
-- approval list and usd. The money columns are minor units of currency; a
-- mandate spending another currency is refused while a per-task cap is set, and
-- its spend never counts toward monthly_spend_maximum. The checks mirror the
-- service's validation so a hand-written row cannot seal an inert policy.
create table workspace_limits (
 org_id text primary key references organizations(id),
 currency text not null default 'usd' check (currency ~ '^[a-z]{3}$'),
 task_spend_maximum bigint check (task_spend_maximum >= 1),
 approval_above bigint check (approval_above >= 1),
 monthly_spend_maximum bigint check (monthly_spend_maximum >= 1),
 task_action_maximum integer check (task_action_maximum >= 1),
 require_approval_for text[] not null default '{}' check (cardinality(require_approval_for) <= 20),
 updated_by text not null,
 updated_at timestamptz not null default now(),
 check (approval_above is null or task_spend_maximum is null or approval_above < task_spend_maximum),
 check (task_spend_maximum is null or monthly_spend_maximum is null or task_spend_maximum <= monthly_spend_maximum)
);

-- A workspace's reserved and committed mandate spend per UTC calendar month,
-- moved in the same transaction as mandate_usage. The reserve is a conditional
-- upsert against workspace_limits.monthly_spend_maximum, so concurrent effects
-- across every mandate in the workspace cannot each pass against a stale total.
-- Rows are kept per mode so test spend never uses up the live budget.
create table org_month_spend (
 org_id text not null references organizations(id),
 mode text not null check (mode in ('live', 'test')),
 month date not null check (month = date_trunc('month', month)::date),
 currency text not null check (currency ~ '^[a-z]{3}$'),
 reserved_minor bigint not null default 0 check (reserved_minor >= 0),
 committed_minor bigint not null default 0 check (committed_minor >= 0),
 updated_at timestamptz not null default now(),
 primary key (org_id, mode, month, currency)
);

-- The month and currency an effect's reservation was counted under, so its
-- release or commit moves the same org_month_spend row even when it settles
-- after the month turns. Null means the effect reserved nothing against the
-- workspace: it carried no spend, or it predates this migration.
alter table operation_effects
 add column spend_month date,
 add column spend_currency text,
 add constraint operation_effects_spend_month_check check ((spend_month is null) = (spend_currency is null));
