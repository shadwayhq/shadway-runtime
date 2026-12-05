-- Capabilities: a mutable head plus an append-only trail of immutable revisions.
-- Unlike an agent, the head carries only what can change without a new contract
-- (status, execution_mode, built_in); the typed contract itself — description,
-- risk, effect, schemas, authorization, and safety semantics — lives in the
-- revision a mandate pins. A schema-breaking change is a NEW capability, never a
-- new revision; only the description (documentation) can change, and that cuts a
-- new revision. So every read joins the head to its current revision.

-- name: InsertCapability :one
insert into capabilities (id, org_id, mode, name, metadata)
values ($1, $2, $3, $4, $5)
returning *;

-- name: InsertCapabilityRevision :one
insert into capability_revisions (
  id, capability_id, revision, description, risk, effect,
  input_schema, output_schema, authorize, verify, idempotency, schema_hash,
  consequence, impacts, material_amount_minor
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
returning *;

-- GetCapability reads a head joined to its current revision — the full public
-- shape in one row.
-- name: GetCapability :one
select
  c.id, c.org_id, c.mode, c.name, c.status, c.execution_mode, c.built_in,
  c.current_revision, c.metadata, c.created_at, c.updated_at,
  r.id as revision_id, r.description, r.risk, r.effect, r.input_schema,
  r.output_schema, r.authorize, r.verify, r.idempotency, r.schema_hash,
  r.consequence, r.impacts, r.material_amount_minor,
  r.kind, r.graph_hash, c.archived_at
from capabilities c
join capability_revisions r on r.capability_id = c.id and r.revision = c.current_revision
where c.id = $1 and c.org_id = $2 and c.mode = $3;

-- GetCapabilityByName resolves a capability the way a mandate grant names it — by
-- name within an org and mode — to the full head+revision shape. The mandate-create
-- service uses it to turn an agent's granted capability names into the pinned
-- revisions and runtime vocabulary the ontology compiler consumes.
-- name: GetCapabilityByName :one
select
  c.id, c.org_id, c.mode, c.name, c.status, c.execution_mode, c.built_in,
  c.current_revision, c.metadata, c.created_at, c.updated_at,
  r.id as revision_id, r.description, r.risk, r.effect, r.input_schema,
  r.output_schema, r.authorize, r.verify, r.idempotency, r.schema_hash,
  r.consequence, r.impacts, r.material_amount_minor,
  r.kind, r.graph_hash, c.archived_at
from capabilities c
join capability_revisions r on r.capability_id = c.id and r.revision = c.current_revision
where c.org_id = $1 and c.mode = $2 and c.name = $3;

-- GetCapabilityForUpdate is GetCapability under a row lock on the head, so an
-- update reads the current revision, decides whether the description changed,
-- and writes the next revision with no interleaving writer. FOR UPDATE OF c
-- locks only the head row, never the append-only revision.
-- name: GetCapabilityForUpdate :one
select
  c.id, c.org_id, c.mode, c.name, c.status, c.execution_mode, c.built_in,
  c.current_revision, c.metadata, c.created_at, c.updated_at,
  r.id as revision_id, r.description, r.risk, r.effect, r.input_schema,
  r.output_schema, r.authorize, r.verify, r.idempotency, r.schema_hash,
  r.consequence, r.impacts, r.material_amount_minor,
  r.kind, r.graph_hash, c.archived_at
from capabilities c
join capability_revisions r on r.capability_id = c.id and r.revision = c.current_revision
where c.id = $1 and c.org_id = $2 and c.mode = $3
for update of c;

-- SetCapabilityExecutionMode flips a capability head between 'unavailable' (the
-- migration default: bound but not runnable) and 'available'. Catalog activation
-- is action-selective — binding a provider descriptor is not enough — so this is
-- the single, explicit write that makes one action executable.
-- name: SetCapabilityExecutionMode :one
update capabilities set execution_mode = $4, updated_at = now()
where org_id = $1 and mode = $2 and name = $3
returning *;

-- UpdateCapabilityHead writes the head's mutable fields. current_revision is
-- bumped by the caller only when the description actually changed.
-- name: UpdateCapabilityHead :one
update capabilities
set status = $4, metadata = $5, current_revision = $6, updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- ListCapabilities returns a page newest first, each head joined to its current
-- revision, resuming strictly after the (created_at, id) cursor when set.
-- name: ListCapabilities :many
select
  c.id, c.org_id, c.mode, c.name, c.status, c.execution_mode, c.built_in,
  c.current_revision, c.metadata, c.created_at, c.updated_at,
  r.id as revision_id, r.description, r.risk, r.effect, r.input_schema,
  r.output_schema, r.authorize, r.verify, r.idempotency, r.schema_hash,
  r.consequence, r.impacts, r.material_amount_minor,
  r.kind, r.graph_hash, c.archived_at
from capabilities c
join capability_revisions r on r.capability_id = c.id and r.revision = c.current_revision
where c.org_id = $1 and c.mode = $2
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (c.created_at, c.id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by c.created_at desc, c.id desc
limit $3;
