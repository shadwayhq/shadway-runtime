-- The commitments read model. Rows are written by the runtime's semantic layer
-- with the Phase 8 lifecycle (offered/conditional/active/discharged/...); the
-- public contract exposes the coarser five-state enum. The projection lives in
-- public_status, computed here in SQL so the value a listing FILTERS on and the
-- value a read RETURNS are one definition that cannot drift.
--
-- The mapping: offered and conditional are promises that already bind future
-- behavior, so they read as active; discharged splits on its recorded
-- resolution (fulfilled vs released); every other status is already public.

-- name: GetCommitment :one
select c.*,
  case
    when c.status in ('offered', 'conditional') then 'active'
    when c.status = 'discharged' and c.resolution = 'released' then 'released'
    when c.status = 'discharged' then 'fulfilled'
    else c.status
  end::text as public_status
from commitments c
where c.id = $1 and c.org_id = $2 and c.mode = $3;

-- ListMandateCommitments returns one mandate's page newest first. The cursor is
-- the (created_at, id) of the previous page's last row; the status filter is
-- over the PUBLIC status, matching what callers see, and an empty array means
-- no filter.
-- name: ListMandateCommitments :many
select c.*,
  case
    when c.status in ('offered', 'conditional') then 'active'
    when c.status = 'discharged' and c.resolution = 'released' then 'released'
    when c.status = 'discharged' then 'fulfilled'
    else c.status
  end::text as public_status
from commitments c
where c.org_id = $1 and c.mode = $2 and c.mandate_id = $3
  and (
    cardinality(sqlc.arg('statuses')::text[]) = 0
    or case
      when c.status in ('offered', 'conditional') then 'active'
      when c.status = 'discharged' and c.resolution = 'released' then 'released'
      when c.status = 'discharged' then 'fulfilled'
      else c.status
    end = any(sqlc.arg('statuses')::text[])
  )
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (c.created_at, c.id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by c.created_at desc, c.id desc
limit $4;

-- InsertCommitment records one promise in the runtime's own lifecycle
-- vocabulary. The write path carries the internal status and resolution; the
-- public projection happens only at read time.
-- name: InsertCommitment :exec
insert into commitments (
  id, org_id, mode, mandate_id, direction, description, party_actor_id,
  status, resolution, due_at, evidence_ids, counterparty_id, created_by,
  created_at, updated_at
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15);
