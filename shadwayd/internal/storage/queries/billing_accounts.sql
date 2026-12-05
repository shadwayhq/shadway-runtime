-- name: LockBillingAccount :exec
select pg_advisory_xact_lock(hashtextextended('billing-account:' || sqlc.arg(org_id)::text,0));

-- name: EnsureBillingAccount :one
insert into billing_accounts (org_id) values ($1)
on conflict (org_id) do update set org_id = excluded.org_id
returning org_id, metronome_customer_id, stripe_customer_id, contract_id, usage_started_at,
 coalesce(balance_cents::text, '')::text as balance_cents, delinquent, payment_hold, payment_method, period_ends_at, synced_at, sync_error, usage_blocked;

-- name: GetBillingAccount :one
select org_id, metronome_customer_id, stripe_customer_id, contract_id, usage_started_at,
 coalesce(balance_cents::text, '')::text as balance_cents, delinquent, payment_hold, payment_method, period_ends_at, synced_at, sync_error, usage_blocked
from billing_accounts where org_id = $1;

-- name: SetBillingStripeCustomer :exec
update billing_accounts set stripe_customer_id = $2 where org_id = $1 and stripe_customer_id is null;

-- name: SetBillingMetronomeCustomer :exec
update billing_accounts set metronome_customer_id = $2 where org_id = $1 and metronome_customer_id is null;

-- Usage before enrollment was never offered for sale, so export starts at the
-- contract, and a fresh sync is requested to pick up the plan's first credit.
-- name: BindBillingContract :exec
update billing_accounts set contract_id = $2, usage_started_at = $3, sync_requested_at = now()
where org_id = $1 and contract_id is null;

-- name: RequestBillingSync :exec
update billing_accounts set sync_requested_at = now() where org_id = $1;

-- name: RequestBillingSyncByStripeCustomer :one
update billing_accounts set sync_requested_at = now() where stripe_customer_id = $1 returning org_id;

-- name: RequestBillingSyncByMetronomeCustomer :one
update billing_accounts set sync_requested_at = now() where metronome_customer_id = $1 returning org_id;

-- Due accounts: anything a webhook or mutation asked about; anything with
-- usage exported since its last read, so exhaustion is noticed within minutes;
-- blocked accounts hourly, because a new month's credit arrives without a
-- webhook while top-ups and card fixes already request a sync; and a daily
-- floor so a missed webhook never leaves an account stale for long. The
-- request survives the claim and is cleared only by a sync that started after
-- it, so a pass that dies mid-flight never loses a webhook's request.
-- name: ClaimDueBillingSyncs :many
with due as (
 select org_id from billing_accounts
 where metronome_customer_id is not null
  and (sync_lease_until is null or sync_lease_until <= now())
  and (sync_requested_at <= now()
   or synced_at is null
   or (usage_blocked and synced_at <= now() - interval '1 hour')
   or (usage_exported_at > synced_at and synced_at <= now() - interval '5 minutes')
   or (synced_at <= now() - interval '5 minutes' and exists (
    select 1 from billing_commands c where c.org_id = billing_accounts.org_id
     and c.kind = 'topup' and c.state = 'pending'))
   or synced_at <= now() - interval '1 day')
 order by sync_requested_at nulls last, synced_at nulls first
 for update skip locked limit $1
)
update billing_accounts b set sync_lease_until = now() + interval '2 minutes'
from due where b.org_id = due.org_id
returning b.org_id, b.metronome_customer_id, b.stripe_customer_id, b.contract_id;

-- name: RecordBillingSync :exec
update billing_accounts set balance_cents = sqlc.narg(balance_cents)::text::numeric, delinquent = $2, payment_method = $3,
 period_ends_at = $4, synced_at = now(), sync_error = '', sync_lease_until = null,
 sync_requested_at = case when sync_requested_at <= sync_lease_until - interval '2 minutes' then null else sync_requested_at end
where org_id = $1;

-- RecordBillingBalance saves a fresh Metronome read when Stripe could not be
-- read. The balance must not wait on Stripe: a top-up that Metronome already
-- credited would otherwise stay invisible, and the organization blocked, for as
-- long as Stripe errors. The card and delinquency flags keep their last good
-- values, the failure is recorded, and a full retry follows in a minute.
-- name: RecordBillingBalance :exec
update billing_accounts set balance_cents = sqlc.narg(balance_cents)::text::numeric, period_ends_at = $2,
 synced_at = now(), sync_error = $3, sync_lease_until = null,
 sync_requested_at = now() + interval '1 minute'
where org_id = $1;

-- name: RecordBillingSyncFailure :exec
update billing_accounts set sync_error = $2, sync_lease_until = null,
 sync_requested_at = now() + interval '1 minute'
where org_id = $1;

-- name: GetBillingUsageBlocked :one
select coalesce((select usage_blocked from billing_accounts where org_id = $1), false)::boolean;

-- name: ListBlockedLiveOperations :many
select o.id from operations o join billing_accounts b on b.org_id = o.org_id
where o.mode = 'live' and b.usage_blocked
 and o.status in ('queued', 'running', 'waiting_input', 'waiting_approval', 'paused')
 and o.cancel_requested_at is null
order by o.updated_at limit $1;

-- ListBillingResumableMandates returns mandates a billing block paused whose
-- organization is no longer blocked.
-- name: ListBillingResumableMandates :many
select m.id, m.org_id, m.mode from mandates m join billing_accounts b on b.org_id = m.org_id
where m.status = 'paused' and m.pause_kind = 'billing' and not b.usage_blocked
order by m.updated_at limit $1;

-- name: UpdateBillingCommand :exec
update billing_commands set state = $2, result = $3,
 completed_at = case when $2 in ('succeeded', 'failed') then now() else completed_at end
where id = $1 and state <> 'succeeded';

-- name: CountRecentPendingBillingCommands :one
select count(*)::bigint from billing_commands
where org_id = $1 and kind = $2 and state = 'pending' and created_at > now() - sqlc.arg(window_seconds)::bigint * interval '1 second';

-- name: SetBillingPaymentHold :one
update billing_accounts set payment_hold = $2 where stripe_customer_id = $1 returning org_id;

-- A top-up whose payment webhook was lost is settled from Stripe by the syncer.
-- name: ListPendingTopUps :many
select id from billing_commands
where org_id = $1 and kind = 'topup' and state = 'pending' and created_at <= now() - interval '2 minutes'
order by created_at;

-- Active live phone numbers of enrolled organizations, oldest first, so the
-- plan's included numbers are the ones held longest.
-- name: ListBillableNumbers :many
select r.id, r.org_id, r.created_at, a.usage_started_at
from managed_resources r join billing_accounts a on a.org_id = r.org_id
where r.mode = 'live' and r.resource_type = 'phone_number' and r.status = 'active'
 and a.contract_id is not null
order by r.org_id, r.created_at, r.id;
