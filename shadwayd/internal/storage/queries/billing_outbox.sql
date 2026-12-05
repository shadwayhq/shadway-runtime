-- Metronome deduplicates on transaction ID for 34 days. Anything still pending
-- near that horizon needs an operator, not another blind retry.
-- name: QuarantineOldBillingExports :exec
update billing_outbox set state = 'quarantined', lease_token = null, lease_until = null,
 last_error = 'delivery unresolved for 33 days; operator reconciliation required'
where state = 'pending' and created_at <= now() - interval '33 days'
 and (lease_until is null or lease_until <= now());

-- The account join is optional so rows from unenrolled organizations can be
-- skipped in the same pass instead of accumulating as pending forever.
-- name: LeaseBillingExports :many
with candidates as (
 select usage_id from billing_outbox
 where state = 'pending' and available_at <= now()
  and (lease_until is null or lease_until <= now())
 order by available_at, usage_id for update skip locked limit sqlc.arg(batch_size)
), leased as (
 update billing_outbox b set lease_token = sqlc.arg(lease_token), lease_until = now() + interval '1 minute', attempts = attempts + 1
 from candidates c where b.usage_id = c.usage_id returning b.usage_id
)
select u.operation_id, u.org_id, u.mandate_id, u.meter, u.unit, u.units, u.at, u.dimensions,
 u.credential_owner, u.correction_of, a.metronome_customer_id, a.contract_id, a.usage_started_at
from leased l join usage_records u on u.operation_id = l.usage_id
left join billing_accounts a on a.org_id = u.org_id;

-- name: SettleBillingExports :execrows
update billing_outbox set state = sqlc.arg(state), delivered_at = case when sqlc.arg(state) = 'delivered' then now() end,
 last_error = sqlc.arg(reason), lease_token = null, lease_until = null
where usage_id = any(sqlc.arg(usage_ids)::text[]) and lease_token = sqlc.arg(lease_token)
 and state = 'pending' and lease_until > now();

-- name: RetryBillingExports :execrows
update billing_outbox set available_at = now() + least(3600, power(2, least(attempts, 12))) * interval '1 second',
 last_error = sqlc.arg(reason), lease_token = null, lease_until = null
where usage_id = any(sqlc.arg(usage_ids)::text[]) and lease_token = sqlc.arg(lease_token)
 and state = 'pending' and lease_until > now();

-- name: MarkBillingUsageExported :exec
update billing_accounts set usage_exported_at = now() where org_id = any(sqlc.arg(org_ids)::text[]);
