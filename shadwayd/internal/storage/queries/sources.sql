-- Source instances and retrieval requests.

-- InsertSourceInstance creates an instance. A repeated insert of the same id
-- is a no-op so built-ins can be ensured on every read.
-- name: InsertSourceInstance :exec
insert into source_instances (
  id, org_id, mode, kind, connection_id, status, scope, descriptor, display_name,
  created_at, updated_at, last_verified_at
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10, $11)
on conflict (id) do nothing;

-- name: GetSourceInstance :one
select * from source_instances where id = $1 and org_id = $2 and mode = $3;

-- name: ListSourceInstances :many
select * from source_instances where org_id = $1 and mode = $2 order by created_at, id;

-- name: FindSourceInstanceByConnection :one
select * from source_instances
where org_id = $1 and mode = $2 and kind = $3 and connection_id = $4;

-- UpdateSourceInstance changes what an operator or a repair may change:
-- the status, the ceiling scope, the descriptor, and the verification time.
-- name: UpdateSourceInstance :one
update source_instances
set status = $4, scope = $5, descriptor = $6, display_name = $7,
    updated_at = $8, last_verified_at = coalesce($9, last_verified_at)
where id = $1 and org_id = $2 and mode = $3
returning *;

-- name: InsertRetrievalRequest :exec
insert into retrieval_requests (
  id, org_id, mode, task_id, operation_id, source_instance_id, kind, allowed, reason,
  request_digest, candidate_count, artifact_id, cost_nano_usd, error, created_at
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
on conflict (task_id, operation_id) do nothing;

-- name: ListRetrievalRequests :many
select * from retrieval_requests where task_id = $1 and org_id = $2 and mode = $3
order by created_at, id;
