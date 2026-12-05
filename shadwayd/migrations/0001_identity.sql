-- shadwayd identity and request control: who is calling, how they authenticate,
-- and the machinery every request passes through — organizations, API keys,
-- actors, the request log, and the idempotency store.
--
-- This is the first migration, so it also sets up two things the rest of the
-- schema relies on:
--   1. The app role's data grants. db-setup.sh already gave the app role USAGE
--      on the schema and locked out DDL; here we make every table and sequence
--      the migrator creates, now and in every later migration, readable and
--      writable by the app role automatically — still never DDL.
--   2. The append_only() guard, used by later tables that must never be
--      rewritten (signed authority, the audit ledger, usage records).

-- From here on, every table and sequence the migrator creates grants the app
-- role row access automatically. Schema-level USAGE and the DDL lockdown were
-- set as a superuser in db-setup.sh.
-- Managed databases used for the hosted beta may expose one owner credential
-- instead of allowing an application to create roles. Preserve the stronger
-- migrator/application split wherever db-setup.sh created it, while allowing a
-- fresh managed database to migrate under its single owner role.
do $$
begin
  if exists (select 1 from pg_roles where rolname = 'shadwayd_migrator')
     and exists (select 1 from pg_roles where rolname = 'shadwayd_app') then
    execute 'alter default privileges for role shadwayd_migrator in schema public '
      'grant select, insert, update, delete on tables to shadwayd_app';
    execute 'alter default privileges for role shadwayd_migrator in schema public '
      'grant usage, select on sequences to shadwayd_app';
  end if;
end;
$$;

-- append_only refuses any UPDATE or DELETE on a table it guards. A correction to
-- such a table is always a new row, never an edit. Enforcing it in the database
-- means even a bug or a stolen app credential cannot rewrite history.
create or replace function append_only() returns trigger
  language plpgsql as $$
begin
  raise exception 'table %.% is append-only: % is not permitted',
    tg_table_schema, tg_table_name, tg_op
    using errcode = 'restrict_violation';
end;
$$;

-- ── organizations ────────────────────────────────────────────────────────────
-- One tenant. An organization owns both live and test data, so unlike almost
-- every other table it carries no mode: it sits above the live/test line.
create table organizations (
  id                  text        primary key check (id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  name                text        not null check (length(name) between 1 and 200),
  -- The API version used for this org's requests when they send no
  -- Shadway-Version header. A date string, e.g. '2026-08-12'.
  default_api_version text        not null,
  metadata            jsonb       not null default '{}',
  created_at          timestamptz not null default now(),
  updated_at          timestamptz not null default now()
);

-- ── api_keys ─────────────────────────────────────────────────────────────────
-- A credential that authenticates requests and fixes the mode. We store only a
-- hash of the secret; the secret itself is shown once, at creation, and never
-- again. A key is revoked, never deleted, so it stays in the audit trail.
create table api_keys (
  id           text        primary key check (id ~ '^ak_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null references organizations (id),
  name         text        not null check (length(name) between 1 and 200),
  mode         text        not null check (mode in ('live', 'test')),
  -- SHA-256 of the full secret. Unique across all orgs so a presented secret
  -- resolves to exactly one key by a single hashed lookup.
  secret_hash  bytea       not null unique,
  last4        text        not null check (last4 ~ '^[0-9A-Za-z]{4}$'),
  status       text        not null default 'active' check (status in ('active', 'revoked')),
  last_used_at timestamptz,
  revoked_at   timestamptz,
  metadata     jsonb       not null default '{}',
  created_at   timestamptz not null default now()
);
create index api_keys_org_idx on api_keys (org_id, created_at desc);

-- ── actors ───────────────────────────────────────────────────────────────────
-- A participant in the audit trail: a machine (an API key acting), a human, an
-- agent, or the organization itself. The service mints a machine actor the first
-- time a key is used, so every recorded action names who did it. Actors are
-- read-only over the API; there is no create endpoint.
create table actors (
  id           text        primary key check (id ~ '^act_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  type         text        not null check (type in ('agent', 'human', 'organization', 'machine')),
  display_name text        not null check (length(display_name) between 1 and 200),
  api_key_id   text        references api_keys (id),
  metadata     jsonb       not null default '{}',
  created_at   timestamptz not null default now()
);
-- At most one machine actor per API key: minting is idempotent under a race.
create unique index actors_one_per_api_key on actors (api_key_id) where api_key_id is not null;

-- ── request_log ──────────────────────────────────────────────────────────────
-- One row per handled request, so any SDK behavior can be explained from the
-- logs. org_id and api_key_id are null when a request fails authentication
-- before an org is known.
create table request_log (
  id              text        primary key check (id ~ '^req_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id          text        references organizations (id),
  api_key_id      text        references api_keys (id),
  mode            text        check (mode in ('live', 'test')),
  method          text        not null,
  path            text        not null,
  status          integer     not null,
  duration_ms     integer     not null check (duration_ms >= 0),
  idempotency_key text,
  created_at      timestamptz not null default now()
);
create index request_log_org_idx on request_log (org_id, created_at desc);

-- ── idempotency_keys ─────────────────────────────────────────────────────────
-- Makes a mutation safe to retry. The first request with a key takes it (the
-- PRIMARY KEY insert is the lock); a retry with the same key and the same
-- request replays the stored response; a retry with the same key but a
-- different request is rejected. Keys are kept at least 24 hours, then purged.
--
-- request_fingerprint is a SHA-256 of the canonical request (method, path,
-- body); a mismatch is how we detect "same key, different request".
create table idempotency_keys (
  org_id              text        not null references organizations (id),
  idempotency_key     text        not null,
  request_fingerprint bytea       not null,
  request_id          text        not null,
  -- Non-null while the first request is still running. A stale lock (older than
  -- the handler could plausibly take) may be taken over by a retry.
  locked_at           timestamptz,
  -- Null until the handler finishes; then the exact response to replay. Stored
  -- as raw bytes, not jsonb: a replay must return byte-for-byte what the first
  -- request returned, and jsonb would reformat it (whitespace, key order).
  response_status     integer,
  response_headers    bytea,
  response_body       bytea,
  created_at          timestamptz not null default now(),
  primary key (org_id, idempotency_key)
);
-- Supports the background purge of keys past their retention window.
create index idempotency_keys_purge_idx on idempotency_keys (created_at);
