-- name: InsertApiKey :one
insert into api_keys (id, org_id, name, mode, secret_hash, last4, metadata)
values ($1, $2, $3, $4, $5, $6, $7)
returning *;

-- name: GetApiKeyBySecretHash :one
select * from api_keys where secret_hash = $1;

-- name: GetApiKey :one
select * from api_keys where id = $1 and org_id = $2;

-- name: TouchApiKey :exec
update api_keys set last_used_at = $2 where id = $1;

-- name: RevokeApiKey :one
update api_keys
set status = 'revoked', revoked_at = coalesce(revoked_at, now())
where id = $1 and org_id = $2
  and (sqlc.arg('caller_mode')::text = 'live' or mode = sqlc.arg('caller_mode')::text)
returning *;

-- ListApiKeys returns a page newest first. The cursor is the (created_at, id)
-- of the last row of the previous page: id breaks ties so two keys created in
-- the same instant are never skipped or shown twice. The caller asks for one
-- more row than the page size to learn whether another page exists.
-- name: ListApiKeys :many
select * from api_keys
where org_id = $1
  and (sqlc.arg('caller_mode')::text = 'live' or mode = sqlc.arg('caller_mode')::text)
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit sqlc.arg('limit');
