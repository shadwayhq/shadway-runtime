-- Routed approvals: one route row per routed ask, and the workspace's default
-- routing.

-- name: InsertApprovalRoute :exec
insert into approval_routes (
  id, org_id, mode, approval_id, need_id, tier, assignee_kind, assignee_ref,
  backup_kind, backup_ref, notify_at, working_hours, on_timeout, fallback, route
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
on conflict do nothing;

-- name: GetApprovalRouteByApproval :one
select * from approval_routes where approval_id = $1;

-- name: GetApprovalRouteByNeed :one
select * from approval_routes where need_id = $1;

-- name: ListApprovalRoutesByApprovals :many
select * from approval_routes where approval_id = any(sqlc.arg('approval_ids')::text[]);

-- ClaimDueEscalations takes routes whose backup is due. A route whose ask is
-- still pending escalates; one whose ask was already decided is settled so the
-- sweep never looks at it again. SKIP LOCKED lets several workers sweep.
-- name: ClaimDueEscalations :many
with due as (
  select r.id, coalesce(a.status, n.status) = 'pending' as open
  from approval_routes r
    left join approvals a on a.id = r.approval_id
    left join operation_needs n on n.id = r.need_id
  where r.escalated_at is null and r.settled_at is null
    and r.notify_at <= sqlc.arg('now')::timestamptz
  order by r.notify_at
  limit sqlc.arg('max_rows')
  for update of r skip locked
)
update approval_routes r
set escalated_at = case when due.open then sqlc.arg('now')::timestamptz end,
    settled_at = case when due.open then null else sqlc.arg('now')::timestamptz end
from due
where r.id = due.id
returning r.id, r.org_id, r.mode, r.approval_id, r.need_id, r.backup_kind, r.backup_ref, due.open;

-- AssigneeUsers resolves an assignee to the people who fill it: the person, or
-- the role's members in the same workspace and mode.
-- name: AssigneeUsers :many
select sqlc.arg('ref')::text as user_id
where sqlc.arg('kind')::text = 'person'
union
select m.user_id from workspace_role_members m
where sqlc.arg('kind')::text = 'role' and m.role_id = sqlc.arg('ref')::text
  and m.org_id = sqlc.arg('org_id')::text and m.mode = sqlc.arg('mode')::text;

-- ApprovalRequestedEventID finds the event an approval was announced with, so
-- an escalation can mail the backup about the same event.
-- name: ApprovalRequestedEventID :one
select e.id from events e
  join approvals a on a.mandate_id = e.mandate_id
where a.id = $1
  and e.dedupe_key = 'mandate.approval_requested:' || a.notification_key;

-- EnqueueApprovalAssigneeDeliveries mails an approval to exactly the listed
-- people, keeping each person's preference: 'off' still sends nothing. It is
-- the routed counterpart of EnqueueNotificationDeliveries.
-- name: EnqueueApprovalAssigneeDeliveries :exec
insert into notification_deliveries (id, org_id, event_id, user_id, kind, next_attempt_at)
select 'ntf_' || upper(substr(md5(sqlc.arg('event_id')::text || ':' || fu.external_user_id), 1, 26)),
       fu.organization_id, sqlc.arg('event_id')::text, fu.external_user_id, 'approval',
       -- Held 90 seconds like every approval email; see EnqueueNotificationDeliveries.
       now() + interval '90 seconds'
from federated_users fu
left join notification_preferences np
  on np.org_id = fu.organization_id and np.user_id = fu.external_user_id
where fu.provider = 'clerk'
  and fu.organization_id = sqlc.arg('org_id')::text
  and fu.external_user_id = any(sqlc.arg('users')::text[])
  and coalesce(np.approvals, 'all') <> 'off'
on conflict (event_id, user_id) do nothing;

-- ExtendApproval moves a pending approval's deadline under "keep waiting".
-- name: ExtendApproval :one
update approvals
set expires_at = sqlc.arg('until')::timestamptz
where notification_key = sqlc.arg('notification_key') and status = 'pending'
returning status;

-- name: GetApprovalStatusByNotificationKey :one
select status from approvals where notification_key = $1;

-- name: CurrentSignedMandate :one
select signed_document from mandate_authority_versions
where mandate_id = $1
order by version desc
limit 1;

-- name: GetEffectConsequence :one
select consequence from operation_effects where operation_id = $1 and effect_index = $2;

-- name: SetNeedExpiry :exec
update operation_needs set expires_at = $2 where id = $1 and status = 'pending';

-- name: GetWorkspaceApprovalSettings :one
select * from workspace_approval_settings where org_id = $1 and mode = $2;

-- name: PutWorkspaceApprovalRoutes :one
insert into workspace_approval_settings (org_id, mode, routes, updated_by, updated_at)
values ($1, $2, $3, $4, now())
on conflict (org_id, mode) do update
set routes = excluded.routes, updated_by = excluded.updated_by, updated_at = now()
returning *;

-- name: RoleHasPendingRoutes :one
select exists (
  select 1 from approval_routes r
    left join approvals a on a.id = r.approval_id
    left join operation_needs n on n.id = r.need_id
  where r.org_id = $1 and r.mode = $2
    and ((r.assignee_kind = 'role' and r.assignee_ref = sqlc.arg('role_id')::text)
      or (r.backup_kind = 'role' and r.backup_ref = sqlc.arg('role_id')::text))
    and coalesce(a.status, n.status) = 'pending'
);
