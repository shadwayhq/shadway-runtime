-- First-use checks of published action revisions.

-- name: GetCapabilityRevisionCheck :one
select * from capability_revision_checks where revision_id = $1;

-- ClaimCapabilityRevisionCheck takes the check for a revision: it inserts a
-- claim when none exists, or takes over a claim whose lease expired or a
-- failure that may be retried. It returns no row when someone else holds the
-- check or it already passed.
-- name: ClaimCapabilityRevisionCheck :one
insert into capability_revision_checks (revision_id, org_id, mode, status, claimed_by, lease_until)
values (sqlc.arg(revision_id), sqlc.arg(org_id), sqlc.arg(mode), 'checking', sqlc.arg(claimed_by), sqlc.arg(lease_until))
on conflict (revision_id) do update
  set status = 'checking', claimed_by = excluded.claimed_by, lease_until = excluded.lease_until,
      retry_after = null, code = '', message = '', updated_at = now()
  where (capability_revision_checks.status = 'checking' and capability_revision_checks.lease_until < sqlc.arg(now)::timestamptz)
     or (capability_revision_checks.status = 'failed' and capability_revision_checks.retry_after < sqlc.arg(now)::timestamptz)
returning *;

-- FinishCapabilityRevisionCheck records the outcome of a claim the caller
-- still holds. It returns no row when the claim was taken over.
-- name: FinishCapabilityRevisionCheck :one
update capability_revision_checks
set status = sqlc.arg(status), lease_until = null, retry_after = sqlc.narg(retry_after),
    code = sqlc.arg(code), message = sqlc.arg(message), checked_at = sqlc.arg(now)::timestamptz, updated_at = now()
where revision_id = sqlc.arg(revision_id) and claimed_by = sqlc.arg(claimed_by) and status = 'checking'
returning *;
