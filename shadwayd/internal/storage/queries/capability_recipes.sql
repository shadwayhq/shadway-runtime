-- Recipe revisions, drafts, archiving, and usage for custom actions and
-- automations. A recipe revision is an ordinary capability revision that also
-- carries the graph and its hash; everything that pins revisions keeps working
-- unchanged.

-- name: InsertCapabilityGraphRevision :one
insert into capability_revisions (
  id, capability_id, revision, description, risk, effect,
  input_schema, output_schema, authorize, verify, idempotency, schema_hash,
  consequence, impacts, material_amount_minor, kind, graph, graph_hash, created_by,
  contract_version, implementation_version, contract_hash, contract, apps,
  title, summary, request, reason, mandate_id
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24,
  $25, $26, $27, $28, $29)
returning *;

-- ContractVersionByHash finds the contract version an earlier revision of a
-- capability published this contract under, and the newest implementation
-- of it. No row means the contract is new.
-- name: ContractVersionByHash :one
select contract_version::integer as contract_version, max(implementation_version)::integer as implementation_version
from capability_revisions
where capability_id = $1 and contract_hash = $2 and contract_version is not null
group by contract_version
order by contract_version desc
limit 1;

-- name: MaxContractVersion :one
select coalesce(max(contract_version), 0)::integer
from capability_revisions
where capability_id = $1;

-- LatestImplementation reads the newest implementation of one contract
-- version of a capability in the caller's scope: what a job pinned to that
-- contract runs.
-- name: LatestImplementation :one
select r.*
from capability_revisions r
join capabilities c on c.id = r.capability_id
where r.capability_id = $1 and c.org_id = $2 and c.mode = $3 and r.contract_version = $4
order by r.implementation_version desc
limit 1;

-- GetCapabilityRevisionByNumber reads one revision of a capability in the
-- caller's scope. The head join scopes it to the organization and mode.
-- name: GetCapabilityRevisionByNumber :one
select r.*
from capability_revisions r
join capabilities c on c.id = r.capability_id
where r.capability_id = $1 and c.org_id = $2 and c.mode = $3 and r.revision = $4;

-- GetCapabilityRevisionByID reads one revision by its id in the caller's scope.
-- The recipe runtime resolves a mandate's pinned revision this way.
-- name: GetCapabilityRevisionByID :one
select r.*
from capability_revisions r
join capabilities c on c.id = r.capability_id
where r.id = $1 and c.org_id = $2 and c.mode = $3;

-- ListCapabilityRevisions pages a capability's revisions newest first,
-- resuming strictly below the after_revision cursor when set.
-- name: ListCapabilityRevisions :many
select r.*
from capability_revisions r
join capabilities c on c.id = r.capability_id
where r.capability_id = $1 and c.org_id = $2 and c.mode = $3
  and (sqlc.narg('after_revision')::int is null or r.revision < sqlc.narg('after_revision')::int)
order by r.revision desc
limit $4;

-- SetCapabilityHeadRevision moves the head to a newly published revision and
-- sets its execution mode in the same statement.
-- name: SetCapabilityHeadRevision :one
update capabilities
set current_revision = $4, execution_mode = $5, updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- ArchiveCapability takes a capability out of new use. Pins keep working.
-- name: ArchiveCapability :one
update capabilities
set status = 'archived', archived_at = coalesce(archived_at, now()), updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- InsertRecipeCapabilityHead creates the head for a first publish.
-- name: InsertRecipeCapabilityHead :one
insert into capabilities (id, org_id, mode, name, execution_mode, metadata)
values ($1, $2, $3, $4, $5, $6)
returning *;

-- ── usage ────────────────────────────────────────────────────────────────────

-- ListCapabilityUsages is everything that still depends on a capability: open
-- mandates pinning any of its revisions, and other capabilities whose current
-- recipe names it. The page is ordered by (kind, id) and resumes strictly
-- after the cursor.
-- name: ListCapabilityUsages :many
with usage as (
  select 'mandate'::text as kind, m.id as id, m.objective as label, m.status as status
  from mandates m
  where m.org_id = sqlc.arg(org_id) and m.mode = sqlc.arg(mode)
    and m.status not in ('completed', 'canceled', 'failed', 'expired')
    and m.capability_revision_ids && array(
      select r.id from capability_revisions r where r.capability_id = sqlc.arg(capability_id)
    )
  union all
  select 'capability'::text as kind, c.id as id, c.name as label, c.status as status
  from capabilities c
  join capability_revisions r on r.capability_id = c.id and r.revision = c.current_revision
  where c.org_id = sqlc.arg(org_id) and c.mode = sqlc.arg(mode)
    and c.id <> sqlc.arg(capability_id) and c.status <> 'archived'
    and r.graph is not null
    and jsonb_path_exists(r.graph, '$.nodes[*].agent.capabilities[*] ? (@ == $name)',
                          jsonb_build_object('name', sqlc.arg(name)::text))
)
select kind, id, label, status from usage
where sqlc.narg('after_kind')::text is null
   or (kind, id) > (sqlc.narg('after_kind')::text, sqlc.narg('after_id')::text)
order by kind, id
limit sqlc.arg(row_limit);

-- ListWorkspaceActions reads the workspace's own graph actions, each with its
-- current revision and the job that made its first one, newest first: what
-- the Actions page lists. A job is named the way the dashboard names it: the
-- title Shadway drafted, else its objective.
-- name: ListWorkspaceActions :many
select
  c.id, c.name, c.status, c.current_revision, c.created_at, c.updated_at,
  r.description, r.title, r.apps, r.contract_version, r.implementation_version,
  f.mandate_id as made_by_mandate, f.reason as made_reason,
  coalesce(nullif(m.metadata->>'title', ''), m.objective, '')::text as made_by_job
from capabilities c
join capability_revisions r on r.capability_id = c.id and r.revision = c.current_revision
join capability_revisions f on f.capability_id = c.id and f.revision = 1
left join mandates m on m.id = f.mandate_id
where c.org_id = $1 and c.mode = $2 and not c.built_in and r.kind = 'action' and r.graph is not null
  and (sqlc.narg('capability_id')::text is null or c.id = sqlc.narg('capability_id'))
order by c.created_at desc, c.id desc;

-- ActionRunStats counts the runs of each of a workspace's actions (or of one),
-- and names the newest run's job.
-- name: ActionRunStats :many
with runs as (
  select rf.capability_id, rf.created_at, o.status, o.mandate_id
  from recipe_firings rf
  join operations o on o.id = rf.operation_id
  where rf.org_id = $1 and rf.mode = $2
    and (sqlc.narg('capability_id')::text is null or rf.capability_id = sqlc.narg('capability_id'))
), newest as (
  select distinct on (capability_id) capability_id, mandate_id
  from runs
  order by capability_id, created_at desc
)
select
  r.capability_id::text as capability_id,
  count(*)::bigint as runs,
  (count(*) filter (where r.status = 'completed'))::bigint as succeeded,
  (count(*) filter (where r.status = 'failed'))::bigint as failed,
  max(r.created_at)::timestamptz as last_at,
  n.mandate_id as last_mandate,
  coalesce(nullif(m.metadata->>'title', ''), m.objective, '')::text as last_job
from runs r
join newest n on n.capability_id = r.capability_id
left join mandates m on m.id = n.mandate_id
group by r.capability_id, n.mandate_id, m.metadata, m.objective;

-- ActionRunsByJob counts one action's runs per job, most recently used first.
-- name: ActionRunsByJob :many
select
  o.mandate_id::text as mandate_id,
  m.status,
  coalesce(nullif(m.metadata->>'title', ''), m.objective, '')::text as job,
  count(*)::bigint as runs,
  max(rf.created_at)::timestamptz as last_at
from recipe_firings rf
join operations o on o.id = rf.operation_id
join mandates m on m.id = o.mandate_id
where rf.capability_id = sqlc.arg(capability_id)::text and rf.org_id = sqlc.arg(org_id) and rf.mode = sqlc.arg(mode)
group by o.mandate_id, m.status, m.metadata, m.objective
order by max(rf.created_at) desc
limit sqlc.arg(row_limit);

-- ListActionChanges reads an action's revisions newest first with who made
-- each: the person, by their actor's name, or the job.
-- name: ListActionChanges :many
select
  r.revision, r.contract_version, r.implementation_version, r.summary, r.request, r.reason,
  r.mandate_id, coalesce(r.created_by, '')::text as created_by, r.created_at,
  coalesce(a.display_name, '')::text as created_by_name,
  coalesce(nullif(m.metadata->>'title', ''), m.objective, '')::text as job
from capability_revisions r
join capabilities c on c.id = r.capability_id
left join actors a on a.id = r.created_by
left join mandates m on m.id = r.mandate_id
where r.capability_id = $1 and c.org_id = $2 and c.mode = $3
order by r.revision desc
limit $4;
