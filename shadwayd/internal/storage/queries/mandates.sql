-- Mandates: the durable unit of responsibility. Creation writes four rows in one
-- transaction (the mandate, its version-1 authority, the first run's task, and the
-- mandate.created event); the runtime reads a task back through LoadMandateForTask,
-- which returns the SIGNED authority document to re-verify before the gateway
-- trusts it.

-- name: InsertMandate :exec
insert into mandates (
  id, org_id, mode, agent_id, agent_revision_id, capability_revision_ids,
  planner_revision, objective, guidance, deadline, expires_at, created_by, metadata, created_at
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, statement_timestamp());

-- InsertAuthorityVersion appends one authority version. Version 1 is written with
-- the mandate (amendment_id null); each amendment adds a later version. The
-- signed_document is the source of truth re-verified on read; authority is a
-- convenience projection.
-- name: InsertAuthorityVersion :exec
insert into mandate_authority_versions (
  mandate_id, version, org_id, mode, authority, signed_document, amendment_id, created_by
) values ($1, $2, $3, $4, $5, $6, $7, $8);

-- GetMandate reads one mandate's head for the API, joined to its agent's name and
-- the public authority projection of its current version — the whole wire shape in
-- one row, so a read never has to fan out for the authority separately.
-- name: GetMandate :one
select m.*, a.name as agent_name, av.authority
from mandates m
  join agents a on a.id = m.agent_id
  join mandate_authority_versions av
    on av.mandate_id = m.id and av.version = m.authority_version
where m.id = $1 and m.org_id = $2 and m.mode = $3;

-- GetMandateAuthority returns the public authority projection for one version, the
-- form the API renders.
-- name: GetMandateAuthority :one
select authority from mandate_authority_versions
where mandate_id = $1 and version = $2;

-- LoadMandateForTask returns everything the runtime's Store port needs to rebuild
-- and verify one run: the tenant scope, the objective, the agent's name (the task
-- family), and the SIGNED runtime mandate of the mandate's current authority
-- version. It joins the task to its mandate and the mandate to that version.
-- name: LoadMandateForTask :one
select t.mandate_id, m.org_id, m.mode, m.objective, m.agent_id, a.name as agent_name,
       cv.signed_document, m.created_by, cv.version as config_version, cv.guidance
from tasks t
  join mandates m on m.id = t.mandate_id
  join agent_revisions a on a.id = m.agent_revision_id
  join mandate_config_versions cv
    on cv.mandate_id = m.id and cv.version = m.config_version
where t.task_id = $1;

-- name: LockMandateConfiguration :one
select * from mandates where id=$1 and org_id=$2 and mode=$3 for update;

-- name: InsertMandateConfiguration :exec
insert into mandate_config_versions(mandate_id,version,org_id,mode,authority_version,guidance,deadline,expires_at,signed_document,created_by,reason)
values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11);

-- name: UpdateMandateConfiguration :exec
update mandates set config_version=$4, guidance=$5, deadline=$6, expires_at=$7, updated_at=now()
where id=$1 and org_id=$2 and mode=$3;

-- ListCreatedMandateTaskIDs finds committed runs that have not yet moved beyond
-- created: a first run, or the newest run a resume or reopen prepared.
-- Re-submitting one to DBOS is safe because task_id is the workflow id; this
-- closes the transaction/scheduler fault boundary without allocating a second
-- mandate or run.
-- name: ListCreatedMandateTaskIDs :many
select t.task_id
from mandates m
join lateral (
  select task_id from tasks where tasks.mandate_id = m.id order by run desc limit 1
) t on true
where m.status = 'created'
order by m.created_at, m.id
limit $1;

-- ListMandates returns a workspace page newest first, resuming strictly after the
-- (created_at, id) cursor when set. The status and agent filters are independent:
-- a null statuses array or a null agent means "no filter on that dimension", so
-- any combination composes (mirrors ListEvents).
-- name: ListMandates :many
select m.*, a.name as agent_name, av.authority
from mandates m
  join agents a on a.id = m.agent_id
  join mandate_authority_versions av
    on av.mandate_id = m.id and av.version = m.authority_version
where m.org_id = $1 and m.mode = $2
  and (sqlc.narg('statuses')::text[] is null or m.status = any(sqlc.narg('statuses')::text[]))
  and (sqlc.narg('agent')::text is null or m.agent_id = sqlc.narg('agent')::text)
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (m.created_at, m.id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by m.created_at desc, m.id desc
limit $3;

-- UpdateMandateStatus moves the server-owned status and refreshes the projected
-- run summary. Status is never assigned by a client; only a command or the running
-- task moves it, and this is the projection those paths write. Bumping status_seq
-- keeps the change ordinal in step so the status_changed event this write is
-- paired with can carry a unique, replay-stable dedupe key.
-- name: UpdateMandateStatus :exec
update mandates
set status = $2, current_summary = $3, waiting_on = $4,
    status_seq = status_seq + 1, updated_at = now()
where id = $1;

-- MoveMandateStatus is the runtime adapter's status projection: it moves status,
-- waiting_on, and a non-empty terminal summary, and it refuses to move a mandate OUT of a terminal
-- status — once completed, failed, expired, or canceled, a late wake event cannot
-- resurrect it. It returns the new change ordinal for the paired event's dedupe
-- key; a no-op (the mandate was already terminal) matches no row and returns no
-- ordinal, which the caller reads as "nothing to announce".
--
-- A live mandate that comes to rest paused with no pause of its own on record
-- while its organization is blocked for billing was paused by that block, and is
-- marked 'billing' so the resume sweep can lift it once the account is paid up.
-- A manual pause already carries 'manual' and keeps it.
-- name: MoveMandateStatus :one
update mandates
set status = sqlc.arg('status'), waiting_on = sqlc.arg('waiting_on'),
    current_summary = case when sqlc.arg('summary')::text <> '' then sqlc.arg('summary') else current_summary end,
    current_approval_id = case when sqlc.arg('status') = 'needs_approval' then current_approval_id else null end,
    pause_kind = case
      when sqlc.arg('status') = 'paused' and pause_kind is null and mode = 'live'
        and exists (select 1 from billing_accounts b where b.org_id = mandates.org_id and b.usage_blocked)
      then 'billing'
      else pause_kind end,
    status_seq = status_seq + 1, updated_at = now()
where id = sqlc.arg('id')
  and status not in ('completed', 'failed', 'expired', 'canceled')
returning status_seq;

-- RequestMandatePause records an out-of-band pause request without claiming the
-- run has already stopped. The runtime consumes the flag at its next durable
-- boundary and projects the actual move to paused. expected_status makes the
-- service's read/check/write sequence a compare-and-set under concurrent commands.
-- name: RequestMandatePause :execrows
update mandates
set pause_requested = true, pause_kind = 'manual',
    current_summary = sqlc.arg('summary'), updated_at = sqlc.arg('at')
where id = sqlc.arg('id') and org_id = sqlc.arg('org_id')
  and mode = sqlc.arg('mode') and status = sqlc.arg('expected_status');

-- MoveMandateByCommand applies an immediate command transition (resume prepares a
-- new run in created; cancel moves directly to canceled). It returns the status
-- ordinal used to deduplicate the paired public event. expected_status is the
-- compare-and-set guard against a concurrent command.
-- name: MoveMandateByCommand :one
update mandates
set status = sqlc.arg('next_status'), pause_requested = false, pause_kind = null,
    current_summary = sqlc.arg('summary'), waiting_on = null, current_approval_id = null,
    status_seq = status_seq + 1, updated_at = sqlc.arg('at')
where id = sqlc.arg('id') and org_id = sqlc.arg('org_id')
  and mode = sqlc.arg('mode') and status = sqlc.arg('expected_status')
returning status_seq;

-- CancelPendingMandateApprovals prevents an old waiting workflow from accepting
-- a decision after its mandate is canceled or deliberately resumed as a new run.
-- name: CancelPendingMandateApprovals :many
update approvals
set status = 'canceled', updated_at = $2
where mandate_id = $1 and status = 'pending'
returning *;

-- LatestMandateTask is the run a resume follows. Its checkpoint is inherited by
-- the new run so a manual pause does not erase accumulated work; its identity also
-- lets a retried resume re-start the exact prepared workflow after an ambiguous
-- scheduler failure instead of allocating another run.
-- name: LatestMandateTask :one
select task_id, run, state from tasks where mandate_id = $1 order by run desc limit 1;

-- name: NextMandateRun :one
select (coalesce(max(run), 0) + 1)::integer as run from tasks where mandate_id = $1;

-- GetMandateAgentRevision returns the immutable agent definition the mandate
-- pinned at creation. Amendments validate replacement authority against this
-- grant, never against a later edit to the agent head.
-- name: GetMandateAgentRevision :one
select ar.name, ar.capabilities
from mandates m
  join agent_revisions ar on ar.id = m.agent_revision_id
where m.id = $1 and m.org_id = $2 and m.mode = $3;

-- LockMandateForAmendment serializes authority writers and exposes the current
-- version and lifecycle status for the service's optimistic concurrency check.
-- name: LockMandateForAmendment :one
select authority_version, config_version, status
from mandates
where id = $1 and org_id = $2 and mode = $3
for update;

-- name: InsertAmendment :exec
insert into amendments (
  id, mandate_id, version, org_id, mode, authority, reason, authorized_by, effective_at
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- UpdateMandateAuthorityHead publishes the authority version and capability
-- revision set that the runtime must reload at its next wake boundary.
-- name: UpdateMandateAuthorityHead :exec
update mandates
set authority_version = $2, capability_revision_ids = $3, updated_at = $4
where id = $1;

-- ListMandateAmendments returns immutable changes newest first. Joining the
-- preceding authority version makes every response self-contained for audit.
-- name: ListMandateAmendments :many
select a.*, previous.authority as previous_authority
from amendments a
  join mandate_authority_versions previous
    on previous.mandate_id = a.mandate_id and previous.version = a.version - 1
where a.mandate_id = $1 and a.org_id = $2 and a.mode = $3
  and (
    sqlc.narg('after_effective')::timestamptz is null
    or (a.effective_at, a.id) < (
      sqlc.narg('after_effective')::timestamptz,
      sqlc.narg('after_id')::text
    )
  )
order by a.effective_at desc, a.id desc
limit $4;

-- GetTaskAuthorityHead is the cheap per-check read behind the verified-mandate
-- cache: the task's mandate id, the config version that is its current signed
-- authority, the control state, and the spend already committed and reserved.
-- It never carries the signed document. mandate_config_versions is append-only,
-- so (mandate_id, config_version) names one immutable document forever; a
-- holder that has verified that document once can reuse the result, while an
-- amend (a new version), a pause or a cancel is seen on the very next read.
-- name: GetTaskAuthorityHead :one
select t.mandate_id, m.config_version, m.status, m.pause_requested,
  coalesce(u.committed_minor, 0)::bigint as committed_minor,
  coalesce(u.reserved_minor, 0)::bigint as reserved_minor
from tasks t
  join mandates m on m.id = t.mandate_id
  left join mandate_usage u on u.mandate_id = m.id
where t.task_id = $1;

-- GetMandateConfigDocument loads one immutable signed configuration version.
-- name: GetMandateConfigDocument :one
select signed_document from mandate_config_versions
where mandate_id = $1 and version = $2;
