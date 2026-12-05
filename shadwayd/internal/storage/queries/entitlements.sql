-- Entitlements are the billing-facing gate over capability execution: which
-- add-ons a tenant holds and how much use the quota allows. Administered by
-- operator commands in the beta; consulted by the execution path before any
-- provider call.

-- UpsertEntitlement grants (or re-grants) an add-on. A conflict reactivates the
-- existing row with the new plan and quota, so granting is idempotent and a
-- lapsed entitlement can be restored without a second identity.
-- name: UpsertEntitlement :one
insert into entitlements (id, org_id, mode, addon, plan, quota_units)
values ($1, $2, $3, $4, $5, $6)
on conflict (org_id, mode, addon) do update set
  status = 'active',
  plan = excluded.plan,
  quota_units = excluded.quota_units,
  updated_at = now()
returning *;

-- name: GetEntitlement :one
select * from entitlements where org_id = $1 and mode = $2 and addon = $3;

-- GetEntitlementForUpdate locks the entitlement row so the effect-intent
-- admission serializes concurrent effects against the same add-on's quota: the
-- winner claims its intent before releasing the lock, so a second admission sees
-- that reservation and cannot over-commit. NoRows means no entitlement, which the
-- caller reads as not-enabled.
-- name: GetEntitlementForUpdate :one
select * from entitlements where org_id = $1 and mode = $2 and addon = $3 for update;

-- name: ListEntitlements :many
select * from entitlements where org_id = $1 and mode = $2 order by addon;

-- name: SetEntitlementStatus :one
update entitlements set status = $4, updated_at = now()
where org_id = $1 and mode = $2 and addon = $3
returning *;

-- SumUsageByAddonSince totals metered units for one capability family within
-- the current quota window. The family is the capability's namespace — the
-- segment before the first dot — matching how add-ons group capabilities.
-- name: SumUsageByAddonSince :one
select coalesce(sum(units), 0)::bigint from usage_records
where org_id = $1 and mode = $2 and split_part(capability, '.', 1) = $3 and at >= $4 and meter = 'action_count';

-- SumProviderCostsByTypeSince aggregates what providers charged us, by resource
-- type and provider, for reconciling a provider invoice against our own
-- records. Operator-facing only.
-- name: SumProviderCostsByTypeSince :many
select coalesce(mr.resource_type, pc.kind)::text as resource_type, pc.provider, pc.currency,
  coalesce(sum(pc.amount_micros) filter (where pc.cost_known), 0)::bigint as amount_micros,
  count(*) filter (where not pc.cost_known and not exists (
    select 1 from provider_costs correction
    where correction.correction_of=pc.operation_id and correction.cost_known
      and correction.org_id=pc.org_id and correction.mode=pc.mode
      and correction.provider=pc.provider and correction.kind=pc.kind
      and correction.currency=pc.currency and correction.occurred_at=pc.occurred_at
      and correction.resource_id is not distinct from pc.resource_id
      and coalesce(nullif(correction.source_operation_id,''),correction.operation_id)
        =coalesce(nullif(pc.source_operation_id,''),pc.operation_id)
  )) as unknown_count,
  coalesce(sum(coalesce(pc.amount_decimal, pc.amount_micros::numeric / 1000000)) filter (where pc.cost_known), 0)::text as amount_decimal
from provider_costs pc
left join managed_resources mr on mr.id = pc.resource_id
where pc.org_id = $1 and pc.mode = $2 and pc.occurred_at >= $3
group by coalesce(mr.resource_type, pc.kind), pc.provider, pc.currency
order by coalesce(mr.resource_type, pc.kind), pc.provider, pc.currency;

-- ListEntitledTenants names every tenant holding an active add-on, so the
-- worker can bring each one's managed catalog up to the deployment's providers.
-- name: ListEntitledTenants :many
select distinct org_id, mode from entitlements where status = 'active' order by org_id, mode;

-- GrantEntitlementIfAbsent grants an add-on a tenant has never held. A row in
-- any status means someone already decided (an admin may have ended it), so
-- it is left as it is.
-- name: GrantEntitlementIfAbsent :execrows
insert into entitlements (id, org_id, mode, addon, plan)
values ($1, $2, $3, $4, $5)
on conflict (org_id, mode, addon) do nothing;

-- name: ListOrganizationIDs :many
select id from organizations order by id;
