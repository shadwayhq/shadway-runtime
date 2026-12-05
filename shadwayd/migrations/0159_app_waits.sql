-- app_waits records an operation paused because an app it uses must be
-- reconnected (its sign-in stopped working) or connected for the first time.
-- Connecting the app resumes every operation waiting on it, so a job picks up
-- where it left off and nothing is sent twice.
create table app_waits (
  operation_id text        primary key references operations (id) on delete cascade,
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  connector_id text        not null check (connector_id ~ '^[a-z][a-z0-9_]{1,62}$'),
  kind         text        not null check (kind in ('reconnect', 'connect')),
  created_at   timestamptz not null default now()
);
create index app_waits_app on app_waits (org_id, mode, connector_id);
