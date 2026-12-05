-- Agents: a mutable head plus an append-only trail of immutable revisions. The
-- head is the current default for new mandates; a revision is what a running
-- mandate pins, so edits never reach back into work already under way.

-- name: InsertAgent :one
insert into agents (id, org_id, mode, name, model, instructions, capabilities, capability_config, metadata, kind, visibility, managed_by)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
returning *;

-- name: InsertAgentRevision :one
insert into agent_revisions (id, agent_id, revision, name, model, instructions, capabilities, capability_config)
values ($1, $2, $3, $4, $5, $6, $7, $8)
returning *;

-- name: GetAgent :one
select * from agents where id = $1 and org_id = $2 and mode = $3;

-- GetAgentRevisionID resolves the immutable revision row a mandate pins from the
-- head's current revision number. The mandate stores this agr_ id, not the integer,
-- so a running mandate always references the exact revision it was created against
-- even after the head advances.
-- name: GetAgentRevisionID :one
select id from agent_revisions where agent_id = $1 and revision = $2;

-- GetAgentForUpdate locks the head so an update reads the current revision,
-- decides whether the change is material, and writes the next revision without a
-- second writer interleaving.
-- name: GetAgentForUpdate :one
select * from agents where id = $1 and org_id = $2 and mode = $3 for update;

-- UpdateAgentHead writes the head's mutable fields. current_revision is computed
-- by the caller: it is bumped only when a pinned field (name, model,
-- instructions, capabilities) actually changed, and left as-is for a
-- status-or-metadata-only edit.
-- name: UpdateAgentHead :one
update agents
set name = $4, model = $5, instructions = $6, capabilities = $7,
    status = $8, metadata = $9, current_revision = $10, capability_config = $11, updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- ListAgents returns a page newest first. The cursor is the (created_at, id) of
-- the previous page's last row; id breaks ties so two agents created in the same
-- instant are neither skipped nor repeated. The caller asks for one extra row to
-- learn whether another page follows.
-- name: ListAgents :many
select * from agents
where org_id = $1 and mode = $2
  and visibility = 'directory'
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $3;
