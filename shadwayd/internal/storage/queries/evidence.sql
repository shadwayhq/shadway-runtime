-- Evidence: located spans of artifacts. Rows are append-only. content_ref is
-- deprecated and null for every row written after 0021; the bytes are reached
-- through the artifact.

-- name: GetEvidence :one
select * from evidence where id = $1 and org_id = $2 and mode = $3;

-- ListMandateEvidence returns one mandate's page newest first. The cursor is
-- the (created_at, id) of the previous page's last row.
-- name: ListMandateEvidence :many
select * from evidence
where org_id = $1 and mode = $2 and mandate_id = $3
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $4;

-- name: ListArtifactEvidence :many
select * from evidence
where artifact_id = $1 and org_id = $2 and mode = $3
order by created_at, id;

-- name: InsertEvidence :exec
insert into evidence (
  id, org_id, mode, mandate_id, type, title, content_type, size_bytes, sha256,
  source, content_ref, produced_by, created_at,
  artifact_id, representation_id, locator, excerpt, source_class, authenticity, directness,
  classification, task_id, operation_id, created_by_kind, counterparty_id, origin_group
) values (
  $1, $2, $3, $4, $5, $6, $7, $8, $9,
  $10, $11, $12, $13,
  $14, $15, $16, $17, $18, $19, $20,
  $21, $22, $23, $24, $25, $26
)
on conflict (id) do nothing;
