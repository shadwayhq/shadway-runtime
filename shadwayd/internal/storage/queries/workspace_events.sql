-- Workspace events: append under the per-workspace sequence, then read back in
-- either direction.

-- name: EnsureWorkspaceEventSeq :exec
insert into workspace_event_seq (org_id, mode) values ($1, $2)
on conflict (org_id, mode) do nothing;

-- TakeWorkspaceEventSeq reserves count sequence numbers and returns the first.
-- The row lock it takes serializes producers within one workspace and mode.
-- name: TakeWorkspaceEventSeq :one
update workspace_event_seq
set next_seq = next_seq + sqlc.arg(count)::bigint
where org_id = $1 and mode = $2
returning (next_seq - sqlc.arg(count)::bigint)::bigint as first_seq;

-- name: InsertWorkspaceEvent :execrows
insert into workspace_events (
  id, org_id, mode, sequence, type, subject_type, subject_id, data, occurred_at, dedupe_key
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
on conflict (org_id, mode, dedupe_key) do nothing;

-- name: GetWorkspaceEvent :one
select * from workspace_events
where id = $1 and org_id = $2 and mode = $3;

-- ListWorkspaceEvents pages newest first, resuming strictly below the
-- before_sequence cursor, optionally narrowed to one subject or type.
-- name: ListWorkspaceEvents :many
select * from workspace_events
where org_id = $1 and mode = $2
  and (sqlc.narg('before_sequence')::bigint is null or sequence < sqlc.narg('before_sequence')::bigint)
  and (sqlc.narg('subject_id')::text is null or subject_id = sqlc.narg('subject_id')::text)
  and (sqlc.narg('type')::text is null or type = sqlc.narg('type')::text)
order by sequence desc
limit $3;

-- WorkspaceEventsAfter reads oldest first strictly after a sequence, for the
-- stream.
-- name: WorkspaceEventsAfter :many
select * from workspace_events
where org_id = $1 and mode = $2 and sequence > $3
order by sequence
limit $4;
