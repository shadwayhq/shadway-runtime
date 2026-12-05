-- Workspace roles: named groups of people an approval can be routed to, such
-- as "Finance" or "Ops lead". Roles belong to one workspace and one mode, like
-- every other workspace resource, so a test-mode role never receives live
-- approvals. Identity comes from Clerk; a role only says which of the
-- workspace's people fill it. Workspace admins manage roles in the dashboard.
create table workspace_roles (
  id          text        primary key,
  org_id      text        not null references organizations (id),
  mode        text        not null check (mode in ('live', 'test')),
  name        text        not null check (char_length(name) between 1 and 100),
  description text        not null default '' check (char_length(description) <= 500),
  created_by  text        not null,
  created_at  timestamptz not null default now(),
  updated_at  timestamptz not null default now()
);
-- Names are how people pick a role in a route, so two roles in one workspace
-- and mode cannot share one, whatever the letter case.
create unique index workspace_roles_name_idx on workspace_roles (org_id, mode, lower(name));
create index workspace_roles_list_idx on workspace_roles (org_id, mode, created_at desc, id desc);

-- One person in one role. user_id is the person's identity-provider user id
-- (the same id notification preferences and deliveries use). org_id and mode
-- repeat the role's scope so membership lookups never cross a tenant.
create table workspace_role_members (
  role_id  text        not null references workspace_roles (id) on delete cascade,
  org_id   text        not null references organizations (id),
  mode     text        not null check (mode in ('live', 'test')),
  user_id  text        not null check (char_length(user_id) between 1 and 200),
  added_by text        not null,
  added_at timestamptz not null default now(),
  primary key (role_id, user_id)
);
create index workspace_role_members_user_idx on workspace_role_members (org_id, mode, user_id);
