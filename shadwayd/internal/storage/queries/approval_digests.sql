-- Daily approval digests.

-- ClaimApprovalDigest takes today's digest for one person: a new row, or a
-- claim whose lease lapsed before it was settled. No row back means another
-- worker has it or it is already settled.
-- name: ClaimApprovalDigest :one
insert into approval_digests (org_id, user_id, digest_date, lease_expires_at)
values (sqlc.arg('org_id'), sqlc.arg('user_id'), sqlc.arg('digest_date'), sqlc.arg('lease_until'))
on conflict (org_id, user_id, digest_date) do update
set attempts = approval_digests.attempts + 1, lease_expires_at = excluded.lease_expires_at, updated_at = now()
where approval_digests.status = 'claimed' and approval_digests.lease_expires_at < sqlc.arg('now')::timestamptz
returning attempts;

-- name: SettleApprovalDigest :exec
update approval_digests
set status = sqlc.arg('status'), approvals = sqlc.arg('approvals'), detail = sqlc.narg('detail'), updated_at = now()
where org_id = sqlc.arg('org_id') and user_id = sqlc.arg('user_id') and digest_date = sqlc.arg('digest_date');

-- DigestSubscribers lists the live workspace members who asked for a daily
-- digest and have not had today's yet.
-- name: DigestSubscribers :many
select np.org_id, np.user_id, o.name as org_name
from notification_preferences np
  join organizations o on o.id = np.org_id
  join federated_users fu
    on fu.provider = 'clerk' and fu.organization_id = np.org_id and fu.external_user_id = np.user_id
  left join approval_digests d
    on d.org_id = np.org_id and d.user_id = np.user_id and d.digest_date = sqlc.arg('digest_date')
where np.approval_digest = 'daily'
  and (d.org_id is null or (d.status = 'claimed' and d.lease_expires_at < sqlc.arg('now')::timestamptz))
order by np.org_id, np.user_id
limit sqlc.arg('max_rows');

-- PendingApprovalsFor lists the live approvals waiting on one person: those
-- routed to them or a role they fill, those routed to them as an escalated
-- backup, and unrouted ones (which anyone in the workspace may decide).
-- name: PendingApprovalsFor :many
select a.id, a.mandate_id, a.question, a.action, a.audience, a.requested_at, a.expires_at, m.objective
from approvals a
  join mandates m on m.id = a.mandate_id
  left join approval_routes r on r.approval_id = a.id
where a.org_id = sqlc.arg('org_id') and a.mode = 'live' and a.status = 'pending'
  and (
    r.id is null
    or (r.assignee_kind = 'person' and r.assignee_ref = sqlc.arg('user_id')::text)
    or (r.assignee_kind = 'role' and exists (
      select 1 from workspace_role_members wm
      where wm.role_id = r.assignee_ref and wm.org_id = a.org_id and wm.mode = 'live' and wm.user_id = sqlc.arg('user_id')::text))
    or (r.escalated_at is not null and r.backup_kind = 'person' and r.backup_ref = sqlc.arg('user_id')::text)
    or (r.escalated_at is not null and r.backup_kind = 'role' and exists (
      select 1 from workspace_role_members wm
      where wm.role_id = r.backup_ref and wm.org_id = a.org_id and wm.mode = 'live' and wm.user_id = sqlc.arg('user_id')::text))
  )
order by a.requested_at
limit 200;
