-- name: LockPlanOrganization :exec
select pg_advisory_xact_lock(hashtextextended('plan:' || sqlc.arg(org_id)::text,0));

-- name: GetEffectivePlan :one
select * from plan_entitlements where org_id=$1 and effective_at<=statement_timestamp()
order by effective_at desc limit 1;

-- name: GetLatestPlan :one
select * from plan_entitlements where org_id=$1 order by effective_at desc limit 1;

-- name: InsertPlanEntitlement :exec
insert into plan_entitlements (version,org_id,plan,effective_at,limits,sandbox_owner_hash,sandbox_activated_at)
values ($1,$2,$3,$4,$5,
 (select sandbox_owner_hash from plan_entitlements where org_id=$2 and effective_at<$4 order by effective_at desc limit 1),
 (select sandbox_activated_at from plan_entitlements where org_id=$2 and effective_at<$4 order by effective_at desc limit 1));

-- name: InsertOwnerSandboxPlan :exec
insert into plan_entitlements (version,org_id,plan,effective_at,limits,sandbox_owner_hash,sandbox_activated_at)
values ($1,$2,'sandbox',$3,$4,$5,$6);

-- name: LockSandboxOwner :exec
select pg_advisory_xact_lock(hashtextextended('sandbox-owner:' || sqlc.arg(owner_hash)::text,0));

-- name: SumSandboxMeter :one
select coalesce(sum(u.units),0)::bigint from usage_records u
where u.mode='live' and u.meter=sqlc.arg(meter)::text
 and u.at >= sqlc.arg(period_start)::timestamptz and u.at < sqlc.arg(period_end)::timestamptz
 and exists (
  select 1 from plan_entitlements p where p.org_id=u.org_id and p.plan='sandbox'
   and p.sandbox_owner_hash=sqlc.arg(owner_hash)::text
   and p.effective_at=(select max(active.effective_at) from plan_entitlements active
    where active.org_id=u.org_id and active.effective_at<=u.at)
 );

-- name: CountOutstandingSandboxActions :one
select count(*)::bigint from effect_intents e
where e.mode='live' and e.state in ('claimed','executed')
 and ((sqlc.arg(meter)::text='deep_search_count' and e.action='research.deep_search')
   or (sqlc.arg(meter)::text='standard_search_count' and e.action in ('research.search','research.find'))
   or (sqlc.arg(meter)::text='email_sent_count' and e.action in ('email.send','mailbox.send','mailbox.reply')))
 and e.created_at >= sqlc.arg(period_start)::timestamptz
 and e.created_at < sqlc.arg(period_end)::timestamptz
 and exists (
  select 1 from plan_entitlements p where p.org_id=e.org_id and p.plan='sandbox'
   and p.sandbox_owner_hash=sqlc.arg(owner_hash)::text
   and p.effective_at=(select max(active.effective_at) from plan_entitlements active
    where active.org_id=e.org_id and active.effective_at<=e.created_at)
 );

-- name: GetPlanCreationUsage :one
select count(*) filter (where status not in ('completed','canceled','failed','expired'))::bigint as open_mandates,
 count(*) filter (where created_at >= date_trunc('day',statement_timestamp() at time zone 'UTC') at time zone 'UTC')::bigint as created_today,
 statement_timestamp()::timestamptz as checked_at
from mandates where org_id=$1;

-- name: PlanVersionExists :one
select exists(select 1 from plan_entitlements where version = $1);
