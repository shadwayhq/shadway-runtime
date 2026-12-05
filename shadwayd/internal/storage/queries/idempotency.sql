-- ClaimIdempotencyKey takes the key for a request, or does nothing if it is
-- already taken. The PRIMARY KEY insert is the lock: exactly one concurrent
-- request wins. The caller reads the row afterward to see whether it won (its
-- own request_id) or must replay/reject an existing one.
-- name: ClaimIdempotencyKey :exec
insert into idempotency_keys (org_id, mode, api_version, idempotency_key, request_fingerprint, request_id, locked_at)
values ($1, $2, $3, $4, $5, $6, now())
on conflict (org_id, mode, api_version, idempotency_key) do nothing;

-- name: GetIdempotencyKey :one
select * from idempotency_keys
where org_id = $1 and mode = $2 and api_version = $3 and idempotency_key = $4;

-- name: CompleteIdempotencyKey :exec
update idempotency_keys
set response_status = $5, response_headers = $6, response_body = $7, locked_at = null
where org_id = $1 and mode = $2 and api_version = $3 and idempotency_key = $4;

-- TakeOverStaleLock re-locks a key whose previous holder crashed (locked_at is
-- old and no response was stored). Returns the row only if the takeover
-- succeeds, so a live holder is never displaced.
-- name: TakeOverStaleLock :one
update idempotency_keys
set request_fingerprint = $5, request_id = $6, locked_at = now()
where org_id = $1 and mode = $2 and api_version = $3 and idempotency_key = $4
  and response_status is null
  and locked_at is not null and locked_at < $7
returning *;

-- ReleaseIdempotencyKey drops a key so the same key may be tried again. Used
-- when the first request failed on the server side (5xx): that is not a
-- definitive outcome to replay, so we let the caller retry rather than caching a
-- failure forever.
-- name: ReleaseIdempotencyKey :exec
delete from idempotency_keys
where org_id = $1 and mode = $2 and api_version = $3 and idempotency_key = $4;

-- name: PurgeIdempotencyKeys :exec
delete from idempotency_keys where created_at < $1;

-- name: InsertRequestLog :exec
insert into request_log (id, org_id, api_key_id, mode, method, path, status, duration_ms, idempotency_key)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9);
