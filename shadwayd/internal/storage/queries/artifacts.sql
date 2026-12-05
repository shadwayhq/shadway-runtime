-- Artifacts, blobs, representations, and relations. Every write is idempotent
-- under its caller-supplied id: a replayed durable step finds the row it wrote.

-- name: UpsertBlob :one
insert into blobs (id, org_id, sha256, size_bytes, object_key, state, legacy, created_at)
values ($1, $2, $3, $4, $5, 'ready', false, $6)
on conflict (org_id, sha256) do update set state = 'ready'
returning *;

-- name: GetBlob :one
select * from blobs where id = $1 and org_id = $2;

-- name: InsertArtifact :exec
insert into artifacts (
  id, org_id, mode, mandate_id, task_id, kind, media_type, filename, size_bytes, sha256, blob_id,
  source_instance_id, external_id, version, uri, retrieved_at, parent_artifact_id,
  classification, audience, accessed_as, state, operation_id, created_at
) values (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
  $12, $13, $14, $15, $16, $17,
  $18, $19, $20, 'ready', $21, $22
)
on conflict do nothing;

-- name: GetArtifact :one
select * from artifacts where id = $1 and org_id = $2 and mode = $3;

-- name: GetArtifactInMandate :one
select * from artifacts where id = $1 and org_id = $2 and mode = $3 and mandate_id = $4;

-- FindArtifactByIdentity resolves the dedupe key: the same bytes from the same
-- source object version in the same mandate is the same artifact.
-- name: FindArtifactByIdentity :one
select * from artifacts
where org_id = $1 and mode = $2 and mandate_id = $3 and sha256 = $4
  and source_instance_id = $5 and external_id = $6 and version = $7;

-- ListMandateArtifacts returns one mandate's page newest first. The cursor is
-- the (created_at, id) of the previous page's last row.
-- name: ListMandateArtifacts :many
select * from artifacts
where org_id = $1 and mode = $2 and mandate_id = $3
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $4;

-- SearchSourceArtifacts is keyword search over one source instance's
-- artifacts in one mandate: a hit matches the query in its filename or in
-- any extracted text. The upload source answers searches with it.
-- name: SearchSourceArtifacts :many
select distinct on (a.created_at, a.id) a.* from artifacts a
left join artifact_representations r on r.artifact_id = a.id
where a.org_id = sqlc.arg('org_id') and a.mode = sqlc.arg('mode')
  and a.mandate_id = sqlc.arg('mandate_id')
  and a.source_instance_id = sqlc.arg('source_instance_id')
  and a.state = 'ready'
  and (
    a.filename ilike '%' || sqlc.arg('query')::text || '%'
    or r.text_search @@ plainto_tsquery('simple', sqlc.arg('query')::text)
  )
order by a.created_at desc, a.id desc
limit sqlc.arg('row_limit');

-- name: InsertRepresentation :exec
insert into artifact_representations (
  id, artifact_id, org_id, mode, kind, media_type, blob_id, size_bytes, sha256, processor, page, text, created_at
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
on conflict do nothing;

-- name: GetRepresentation :one
select * from artifact_representations where id = $1 and org_id = $2 and mode = $3;

-- FindRepresentation resolves the natural key so a replayed insert that lost
-- the id race returns the row that won.
-- name: FindRepresentation :one
select * from artifact_representations
where artifact_id = $1 and kind = $2 and processor = $3 and page = $4;

-- name: ListRepresentations :many
select * from artifact_representations
where artifact_id = $1 and org_id = $2 and mode = $3
order by kind, page nulls first, id;

-- name: InsertRelation :exec
insert into artifact_relations (from_id, to_id, kind) values ($1, $2, $3)
on conflict do nothing;

-- name: ListRelations :many
select r.from_id, r.to_id, r.kind from artifact_relations r
where r.from_id = $1 or r.to_id = $1
order by r.from_id, r.to_id, r.kind;

-- CountArtifactsInOrg checks that every id in a set belongs to one org and
-- mode, so a relation cannot be written across tenants.
-- name: CountArtifactsInScope :one
select count(*) from artifacts where id = any($1::text[]) and org_id = $2 and mode = $3;

-- ListOrphanBlobs returns blobs older than the cutoff that no artifact or
-- representation references. The garbage collector deletes their objects.
-- name: ListOrphanBlobs :many
select b.* from blobs b
where b.created_at < $1 and b.legacy = false
  and not exists (select 1 from artifacts a where a.blob_id = b.id)
  and not exists (select 1 from artifact_representations r where r.blob_id = b.id)
order by b.created_at
limit $2;

-- name: DeleteBlob :exec
delete from blobs where id = $1;
