-- name: InsertOrganization :exec
insert into organizations (id, name, default_api_version, metadata)
values ($1, $2, $3, $4);

-- name: GetOrganization :one
select * from organizations where id = $1;

-- name: UpdateOrganization :one
update organizations
set name = coalesce(sqlc.narg('name'), name),
    default_api_version = coalesce(sqlc.narg('default_api_version'), default_api_version),
    metadata = coalesce(sqlc.narg('metadata'), metadata),
    updated_at = now()
where id = $1
returning *;
