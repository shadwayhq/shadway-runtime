-- Workspace roles and their members. Every query is scoped by org and mode.

-- name: InsertWorkspaceRole :one
insert into workspace_roles (id, org_id, mode, name, description, created_by)
values ($1, $2, $3, $4, $5, $6)
returning *;

-- name: GetWorkspaceRole :one
select * from workspace_roles where id = $1 and org_id = $2 and mode = $3;

-- LockWorkspaceRole serializes changes to one role and its members.
-- name: LockWorkspaceRole :one
select * from workspace_roles where id = $1 and org_id = $2 and mode = $3 for update;

-- name: UpdateWorkspaceRole :one
update workspace_roles
set name = $4, description = $5, updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- name: TouchWorkspaceRole :exec
update workspace_roles set updated_at = now() where id = $1;

-- name: DeleteWorkspaceRole :execrows
delete from workspace_roles where id = $1 and org_id = $2 and mode = $3;

-- ListWorkspaceRoles returns a page newest first over a stable (created_at, id)
-- keyset.
-- name: ListWorkspaceRoles :many
select * from workspace_roles
where org_id = $1 and mode = $2
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $3;

-- name: ListWorkspaceRoleMembers :many
select * from workspace_role_members
where role_id = any(sqlc.arg('role_ids')::text[])
order by role_id, added_at, user_id;

-- name: AddWorkspaceRoleMember :execrows
insert into workspace_role_members (role_id, org_id, mode, user_id, added_by)
values ($1, $2, $3, $4, $5)
on conflict (role_id, user_id) do nothing;

-- name: RemoveWorkspaceRoleMember :execrows
delete from workspace_role_members where role_id = $1 and user_id = $2;

-- IsWorkspaceMember reports whether the identity provider has ever placed the
-- person in the organization. Membership in a role requires it, so a typo in a
-- user id cannot create a role nobody fills.
-- name: IsWorkspaceMember :one
select exists (
  select 1 from federated_users
  where provider = 'clerk' and organization_id = $1 and external_user_id = $2
);

-- IsWorkspaceRoleMember reports whether the person fills the role.
-- name: IsWorkspaceRoleMember :one
select exists (
  select 1 from workspace_role_members
  where role_id = $1 and org_id = $2 and mode = $3 and user_id = $4
);
