-- MintMachineActor creates the one machine actor for an API key, or returns the
-- existing one. The partial unique index on api_key_id makes the insert a no-op
-- on a race; the caller then reads the winner.
-- name: MintMachineActor :exec
insert into actors (id, org_id, mode, type, display_name, api_key_id)
values ($1, $2, $3, 'machine', $4, $5)
on conflict (api_key_id) where api_key_id is not null do nothing;

-- name: GetActorByApiKey :one
select * from actors where api_key_id = $1;

-- name: GetActor :one
select * from actors where id = $1 and org_id = $2;

-- ListActors returns a page newest first. The cursor is the (created_at, id) of
-- the previous page's last row; id breaks ties so two actors created in the same
-- instant are neither skipped nor repeated.
-- name: ListActors :many
select * from actors
where org_id = $1 and mode = $2
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $3;
