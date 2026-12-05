-- name: GetModelConnection :one
select * from model_connections where org_id=$1 and vendor=$2;

-- name: PutModelConnection :one
-- A rotation clears the previous key's error: the new key has not failed yet.
insert into model_connections(id,org_id,vendor,encrypted_key)
values ($1,$2,$3,$4)
on conflict(org_id,vendor) do update set encrypted_key=excluded.encrypted_key,
 status='active',version=model_connections.version+1,updated_at=now(),
 last_error=null,last_error_at=null
returning id, vendor, version, status, created_at, updated_at, last_used_at, last_error_at, last_error;

-- name: RevokeModelConnection :execrows
update model_connections set encrypted_key=null,status='revoked',version=version+1,updated_at=now()
where org_id=$1 and id=$2 and status='active';

-- name: ListModelConnections :many
select id,vendor,version,status,created_at,updated_at,last_used_at,last_error_at,last_error
from model_connections where org_id=$1 order by created_at,id;

-- name: MarkModelConnectionUsed :exec
-- The version guard keeps a slow write for an old key from landing on the key
-- that replaced it. The recency guard is the cross-instance half of the
-- once-a-minute throttle; each instance also throttles in memory.
update model_connections set last_used_at=sqlc.arg(used_at)::timestamptz
where org_id=sqlc.arg(org_id) and id=sqlc.arg(id) and version=sqlc.arg(version) and status='active'
 and (last_used_at is null or last_used_at < sqlc.arg(used_at)::timestamptz - interval '1 minute');

-- name: MarkModelConnectionFailed :exec
update model_connections set last_error_at=sqlc.arg(failed_at)::timestamptz,last_error=sqlc.arg(message)::text
where org_id=sqlc.arg(org_id) and id=sqlc.arg(id) and version=sqlc.arg(version) and status='active';

-- name: CompleteModelConnectionCommand :exec
update billing_commands set state='succeeded',result=$2,completed_at=now()
where id=$1 and state='pending' and kind in ('model_connection_put','model_connection_revoke');
