-- Connections to business apps. Every read is scoped to the org and mode;
-- encrypted_credentials leaves this file only through GetConnectionSecret,
-- which the executing path calls after an Allow verdict.

-- name: InsertConnection :one
insert into connections (id, org_id, mode, connector_id, status, auth_kind, display_name, settings, created_by)
values ($1, $2, $3, $4, 'pending', $5, $6, $7, $8)
returning id, org_id, mode, connector_id, status, auth_kind, display_name, account_label, settings, granted_scopes,
 credential_expires_at, (broker_account_id is not null)::boolean as brokered, created_by, created_at, updated_at, last_used_at, last_tested_at, last_error_at, last_error;

-- name: GetConnection :one
select id, org_id, mode, connector_id, status, auth_kind, display_name, account_label, settings, granted_scopes,
 credential_expires_at, (broker_account_id is not null)::boolean as brokered, created_by, created_at, updated_at, last_used_at, last_tested_at, last_error_at, last_error
from connections where org_id = $1 and mode = $2 and id = $3;

-- name: ListConnections :many
select id, org_id, mode, connector_id, status, auth_kind, display_name, account_label, settings, granted_scopes,
 credential_expires_at, (broker_account_id is not null)::boolean as brokered, created_by, created_at, updated_at, last_used_at, last_tested_at, last_error_at, last_error
from connections
where org_id = sqlc.arg('org_id') and mode = sqlc.arg('mode') and status <> 'revoked'
  and (sqlc.narg('connector_id')::text is null or connector_id = sqlc.narg('connector_id')::text)
  and (sqlc.narg('after_created')::timestamptz is null
       or (created_at, id) > (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text))
order by created_at, id
limit sqlc.arg('page_limit');

-- name: GetConnectionSecret :one
select id, org_id, mode, connector_id, status, auth_kind, settings, encrypted_credentials, credential_version,
 credential_expires_at, broker_account_id
from connections where org_id = $1 and mode = $2 and id = $3;

-- ActivateConnection stores the first credentials of a pending connection.
-- name: ActivateConnection :execrows
update connections set status = 'active', encrypted_credentials = sqlc.narg('encrypted_credentials'),
 broker_account_id = sqlc.narg('broker_account_id'), credential_expires_at = sqlc.narg('expires_at'),
 granted_scopes = sqlc.arg('granted_scopes'), account_label = sqlc.narg('account_label'),
 settings = settings || sqlc.arg('settings')::jsonb,
 credential_version = credential_version + 1, updated_at = now(), last_error = null, last_error_at = null
where org_id = sqlc.arg('org_id') and mode = sqlc.arg('mode') and id = sqlc.arg('id') and status in ('pending','needs_attention');

-- RotateConnectionCredentials stores refreshed credentials. The version guard
-- makes concurrent refreshes safe: the loser rereads and uses the winner's.
-- name: RotateConnectionCredentials :execrows
update connections set encrypted_credentials = sqlc.arg('encrypted_credentials'),
 credential_expires_at = sqlc.narg('expires_at'), credential_version = credential_version + 1, updated_at = now()
where org_id = sqlc.arg('org_id') and mode = sqlc.arg('mode') and id = sqlc.arg('id')
  and credential_version = sqlc.arg('version') and status = 'active';

-- name: MarkConnectionUsed :exec
update connections set last_used_at = sqlc.arg('used_at')::timestamptz
where id = sqlc.arg('id') and status = 'active'
  and (last_used_at is null or last_used_at < sqlc.arg('used_at')::timestamptz - interval '1 minute');

-- MarkConnectionFailed records a refused credential and flags the connection
-- for a person to reconnect.
-- name: MarkConnectionFailed :exec
update connections set status = 'needs_attention', last_error_at = sqlc.arg('failed_at')::timestamptz,
 last_error = sqlc.arg('message')::text, updated_at = now()
where id = sqlc.arg('id') and status = 'active';

-- name: MarkConnectionTested :exec
update connections set last_tested_at = sqlc.arg('tested_at')::timestamptz,
 last_error_at = case when sqlc.narg('message')::text is null then last_error_at else sqlc.arg('tested_at')::timestamptz end,
 last_error = sqlc.narg('message')::text,
 status = case when status = 'needs_attention' and sqlc.narg('message')::text is null then 'active' else status end
where org_id = sqlc.arg('org_id') and mode = sqlc.arg('mode') and id = sqlc.arg('id');

-- name: RevokeConnection :one
update connections set status = 'revoked', encrypted_credentials = null, broker_account_id = null,
 updated_at = now()
where org_id = $1 and mode = $2 and id = $3 and status <> 'revoked'
returning id;

-- name: InsertConnectionOAuthState :exec
insert into connection_oauth_states (nonce_hash, connection_id, org_id, mode, step, encrypted_verifier, return_url, expires_at)
values ($1, $2, $3, $4, $5, $6, $7, $8);

-- ConsumeConnectionOAuthState claims a state once. An expired or used state
-- returns no row.
-- name: ConsumeConnectionOAuthState :one
update connection_oauth_states set consumed_at = now()
where nonce_hash = $1 and consumed_at is null and expires_at > now()
returning connection_id, org_id, mode, step, encrypted_verifier, return_url;

-- name: DeleteExpiredConnectionOAuthStates :execrows
delete from connection_oauth_states where expires_at < now() - interval '1 day';

-- name: UpsertConnectorRequest :one
insert into connector_requests (id, org_id, connector_id, requested_by, intended_use)
values ($1, $2, $3, $4, $5)
on conflict (org_id, connector_id, requested_by)
do update set intended_use = excluded.intended_use, updated_at = now()
returning id, org_id, connector_id, requested_by, intended_use, created_at, updated_at;

-- name: CountConnectorRequests :many
select connector_id, count(*)::bigint as requests from connector_requests
where org_id = $1 group by connector_id;

-- name: ClaimConnectorEffect :one
-- A released claim is re-taken; any other existing row is returned as is.
-- inserted is true when the caller now owns the attempt.
with claimed as (
  insert into connector_effects (connection_id, idempotency_key, fingerprint, state)
  values ($1, $2, $3, 'pending')
  on conflict (connection_id, idempotency_key) do update
    set state = 'pending', fingerprint = excluded.fingerprint, output = null, error_code = null, error_message = null, updated_at = now()
    where connector_effects.state = 'released' and connector_effects.fingerprint = excluded.fingerprint
  returning connection_id, idempotency_key, fingerprint, state, output, error_code, error_message, true as inserted
)
select connection_id, idempotency_key, fingerprint, state, output, error_code, error_message, inserted from claimed
union all
select connection_id, idempotency_key, fingerprint, state, output, error_code, error_message, false as inserted
from connector_effects e
where e.connection_id = $1 and e.idempotency_key = $2 and not exists (select 1 from claimed);

-- name: CompleteConnectorEffect :exec
update connector_effects set state = $3, output = $4, error_code = $5, error_message = $6, updated_at = now()
where connection_id = $1 and idempotency_key = $2 and state = 'pending';

-- name: UpsertConnectorWatch :one
insert into connector_watches (id, connection_id, trigger_key, params, params_key, hook_id)
values ($1, $2, $3, $4, $5, $6)
on conflict (connection_id, trigger_key, params_key) do update set status = 'active', updated_at = now()
returning *;

-- name: GetConnectorWatchByHook :one
select w.*, c.org_id, c.mode, c.connector_id from connector_watches w join connections c on c.id = w.connection_id
where w.hook_id = $1 and w.status = 'active' and c.status = 'active';

-- name: GetConnectorWatch :one
select * from connector_watches where id = $1;

-- name: DeleteConnectorWatch :one
delete from connector_watches where connection_id = $1 and trigger_key = $2 and params_key = $3 returning *;

-- name: ListDueConnectorWatches :many
select w.*, c.org_id, c.mode, c.connector_id from connector_watches w join connections c on c.id = w.connection_id
where w.status = 'active' and c.status = 'active' and w.next_poll_at <= sqlc.arg('now')::timestamptz
order by w.next_poll_at limit sqlc.arg('page_limit');

-- name: ListRenewableConnectorWatches :many
select w.*, c.org_id, c.mode, c.connector_id from connector_watches w join connections c on c.id = w.connection_id
where w.status = 'active' and c.status = 'active' and w.vendor_subscription_id is not null
  and w.subscription_expires_at <= sqlc.arg('before')::timestamptz
order by w.subscription_expires_at limit sqlc.arg('page_limit');

-- AdvanceConnectorWatch moves the cursor forward only from the value the
-- poller read, so two pollers cannot both advance past the same changes.
-- name: AdvanceConnectorWatch :execrows
update connector_watches set cursor = sqlc.narg('new_cursor'), last_polled_at = sqlc.arg('polled_at')::timestamptz,
 next_poll_at = sqlc.arg('next_poll_at')::timestamptz, last_error = sqlc.narg('last_error'), updated_at = now()
where id = sqlc.arg('id') and cursor is not distinct from sqlc.narg('old_cursor');

-- name: SetConnectorWatchSubscription :exec
update connector_watches set vendor_subscription_id = sqlc.narg('vendor_subscription_id'),
 vendor_resource_id = sqlc.narg('vendor_resource_id'), vendor_resource = sqlc.narg('vendor_resource'),
 subscription_expires_at = sqlc.narg('expires_at'), updated_at = now()
where id = sqlc.arg('id');

-- name: NudgeConnectorWatch :exec
update connector_watches set next_poll_at = sqlc.arg('at')::timestamptz, updated_at = now()
where id = sqlc.arg('id') and next_poll_at > sqlc.arg('at')::timestamptz;

-- name: InsertConnectorEvent :execrows
insert into connector_events (id, watch_id, connection_id, org_id, mode, trigger_key, event_key, item_id, payload)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
on conflict (watch_id, event_key) do nothing;
