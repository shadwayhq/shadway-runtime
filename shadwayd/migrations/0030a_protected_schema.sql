-- The protected-data plane: subjects, the slots they hold, the immutable
-- encrypted value versions under each slot, protected blobs, and an append-only
-- access trail. This is the durable half of the rule the plane exists to keep:
-- the model reasons over aliases and approved projections; plaintext lives only
-- inside the broker and the exact authorized sink; every durable surface here
-- carries ciphertext, never a value.
--
-- Isolation is the point of this migration, and it is enforced by Postgres, not
-- by convention:
--
--   1. Everything lives in a SEPARATE schema `protected`, owned by the migrator.
--      A new schema grants USAGE to its owner only — PUBLIC gets nothing, unlike
--      the special `public` schema. So the application role (shadwayd_app) has no
--      access to anything here by default: not the ciphertext, not even the
--      operational metadata, not the knowledge that the schema exists. That is
--      strictly stronger than a column-level REVOKE on the ciphertext columns,
--      and it needs no maintenance as columns come and go. The broker reaches
--      this schema through its OWN role (shadwayd_protected) on its own pool.
--
--   2. This schema takes no foreign keys into `public`. A subject's org and an
--      actor id are stored as pattern-checked text, not references to
--      public.organizations / public.actors. A cross-schema FK would force the
--      protected role to hold privileges in `public` and couple the two fault
--      domains; keeping the boundary clean is worth enforcing referential
--      integrity for these two columns in the application instead.
--
--   3. append_only is redefined inside `protected` rather than reusing
--      public.append_only, so the protected role never needs USAGE on `public`.
--
-- Operational metadata (kind, status, subject, timestamps) is plaintext so the
-- broker can list and govern without decrypting. The masked/derived DISPLAY form
-- a person is shown (last4, issuer) is itself encrypted (display_ciphertext) and
-- reaches a caller only through an approved projection, never in the clear.

create schema protected;

-- Future tables the migrator creates in this schema grant the protected role row
-- access automatically, matching how 0001 set this up for `public`. Guarded by
-- role existence so a single-owner managed database (no separate protected role)
-- is a no-op. This covers migrations that add tables here later (0031 onward).
do $$
begin
  if exists (select 1 from pg_roles where rolname = 'shadwayd_protected') then
    execute 'alter default privileges for role shadwayd_migrator in schema protected '
      'grant select, insert, update, delete on tables to shadwayd_protected';
    execute 'alter default privileges for role shadwayd_migrator in schema protected '
      'grant usage, select on sequences to shadwayd_protected';
  end if;
end;
$$;

-- append_only refuses any UPDATE or DELETE on a table it guards: a correction is
-- always a new row. It is defined here, in `protected`, so the audit trail's
-- immutability does not depend on a function in another schema the protected
-- role cannot reach.
create or replace function protected.append_only() returns trigger
  language plpgsql as $$
begin
  raise exception 'table %.% is append-only: % is not permitted',
    tg_table_schema, tg_table_name, tg_op
    using errcode = 'restrict_violation';
end;
$$;

-- ── subjects ─────────────────────────────────────────────────────────────────
-- The person, household, or business a set of protected values belongs to. Like
-- organizations, a subject sits above the live/test line only in that one org
-- owns it; a subject's values are per-mode, so mode lives on the value, not here.
create table protected.subjects (
  id           text        primary key check (id ~ '^psub_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  kind         text        not null check (kind in ('person', 'household', 'business')),
  -- A human-friendly label for the subject ("Jane's household"). Not itself a
  -- protected value; it names the folder, not its contents.
  display_name text        not null default '' check (length(display_name) <= 200),
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);
create index subjects_org_idx on protected.subjects (org_id, created_at desc);

-- ── subject_memberships ──────────────────────────────────────────────────────
-- Who may act on a subject's values, and in what capacity. The broker derives an
-- actor's authority over a subject from this table before it authorizes any
-- disclosure. actor_id names a public.actors row but is not an FK (see the
-- isolation note above); the application keeps it consistent.
create table protected.subject_memberships (
  id          text        primary key check (id ~ '^psm_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  subject_id  text        not null references protected.subjects (id),
  actor_id    text        not null check (actor_id ~ '^act_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  role        text        not null check (role in ('owner', 'member', 'viewer')),
  permissions jsonb       not null default '{}',
  created_at  timestamptz not null default now(),
  unique (subject_id, actor_id)
);

-- ── slots ────────────────────────────────────────────────────────────────────
-- The stable, dotted name for one value a subject holds
-- ("health_insurance.aetna.member_id"). Values under a slot are immutable
-- versions; the slot points at the current one. current_value_id is nullable
-- because a slot is created the moment its first value is written, and the FK to
-- protected.values is added after that table exists (the two reference each
-- other).
create table protected.slots (
  id               text        primary key check (id ~ '^pslt_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  subject_id       text        not null references protected.subjects (id),
  key              text        not null check (key ~ '^[a-z0-9_]+(\.[a-z0-9_]+)*$'),
  current_value_id text,
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now(),
  unique (subject_id, key)
);

-- ── values ───────────────────────────────────────────────────────────────────
-- One immutable, encrypted version of a slot's value. ciphertext, wrapped_dek,
-- and display_ciphertext are the only secrets and the reason the app role has no
-- reach into this schema. The key columns (provider, kek id/version, wrapped_dek)
-- are the envelope P2 rotates: rewrapping a value under a new KEK version rewrites
-- only wrapped_dek and kek_version, never the ciphertext or its AAD.
--
-- Delete is crypto-erase: wrapped_dek is nulled and deleted_at is stamped, which
-- makes the value unrecoverable immediately even though the row (and its audit
-- links) survive until the retention sweeper hard-deletes it. Supersede writes a
-- new version, repoints the slot, and stamps superseded_by on the old row.
create table protected.values (
  id                 text        primary key check (id ~ '^prv_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id             text        not null check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  mode               text        not null check (mode in ('live', 'test')),
  subject_id         text        not null references protected.subjects (id),
  slot_id            text        not null references protected.slots (id),
  version            integer     not null check (version >= 1),
  kind               text        not null check (length(kind) between 1 and 64),
  class              text        not null check (length(class) between 1 and 64),
  exposure           text        not null check (length(exposure) between 1 and 64),
  ciphertext         bytea       not null,
  -- The encrypted masked/derived display form (last4, issuer). Null when the
  -- value has no separate display projection. Sealed under the value's DEK with
  -- its own AAD, so it can never be swapped for the value ciphertext.
  display_ciphertext bytea,
  key_provider       text        not null check (length(key_provider) between 1 and 32),
  kek_id             text        not null,
  kek_version        text        not null,
  -- Null once the value is crypto-erased: the DEK is gone and the ciphertext can
  -- never be opened again.
  wrapped_dek        bytea,
  verified_at        timestamptz,
  expires_at         timestamptz,
  superseded_by      text        references protected.values (id),
  deleted_at         timestamptz,
  created_at         timestamptz not null default now(),
  unique (slot_id, version)
);
create index values_subject_idx on protected.values (subject_id, created_at desc);
create index values_slot_idx on protected.values (slot_id, version desc);

-- Close the slot <-> value cycle now that both tables exist.
alter table protected.slots
  add constraint slots_current_value_fk
  foreign key (current_value_id) references protected.values (id);

-- ── blobs ────────────────────────────────────────────────────────────────────
-- A protected file (an ID scan, an insurance card). The bytes are chunked and
-- sealed under one DEK (P2's streaming envelope); the authenticated manifest is
-- stored here and the sealed chunks in protected.blob_chunks. object_key is
-- reserved for moving chunk bytes to an object store later — the ciphertext is
-- opaque wherever it lives — and is null while chunks live in the database.
create table protected.blobs (
  id                 text        primary key check (id ~ '^pblb_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id             text        not null check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  mode               text        not null check (mode in ('live', 'test')),
  subject_id         text        not null references protected.subjects (id),
  slot_id            text        not null references protected.slots (id),
  version            integer     not null check (version >= 1),
  kind               text        not null check (length(kind) between 1 and 64),
  class              text        not null check (length(class) between 1 and 64),
  exposure           text        not null check (length(exposure) between 1 and 64),
  content_type       text        not null default '' check (length(content_type) <= 255),
  size               bigint      not null check (size >= 0),
  -- The sealed, authenticated manifest (nonce prefix, chunk count, total size).
  -- The reader verifies it before any chunk.
  manifest           bytea       not null,
  -- The clear nonce prefix the reader needs to open the manifest. A nonce is not
  -- secret; the manifest holds an authenticated copy the reader checks this
  -- against, so neither can be swapped.
  nonce_prefix       bytea       not null,
  object_key         text,
  key_provider       text        not null check (length(key_provider) between 1 and 32),
  kek_id             text        not null,
  kek_version        text        not null,
  wrapped_dek        bytea,
  verified_at        timestamptz,
  expires_at         timestamptz,
  superseded_by      text        references protected.blobs (id),
  deleted_at         timestamptz,
  created_at         timestamptz not null default now(),
  unique (slot_id, version)
);
create index blobs_subject_idx on protected.blobs (subject_id, created_at desc);

-- The sealed chunks of a blob, in order. Each is one AES-GCM segment under the
-- blob's DEK; the per-chunk AAD binds its index and the total count, so a missing,
-- duplicated, reordered, or cross-blob chunk fails to open.
create table protected.blob_chunks (
  blob_id     text        not null references protected.blobs (id),
  chunk_index integer     not null check (chunk_index >= 0),
  ciphertext  bytea       not null,
  primary key (blob_id, chunk_index)
);

-- ── access_events ────────────────────────────────────────────────────────────
-- The append-only account of everything that happens to a protected value or
-- blob: created, superseded, deleted, and (from P4) the disclosure lifecycle
-- requested/authorized/denied/materialized/delivered. It never holds a value or a
-- projection, only that an event occurred and who caused it. The disclosure
-- states are recorded in the same transaction as the row change they describe.
create table protected.access_events (
  id           bigint      generated always as identity primary key,
  org_id       text        not null check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  mode         text        not null check (mode in ('live', 'test')),
  subject_id   text        not null,
  value_id     text,
  blob_id      text,
  event        text        not null check (event in (
                 'created', 'superseded', 'deleted',
                 'requested', 'authorized', 'denied',
                 'materialized', 'delivered', 'delivery_unknown', 'failed')),
  actor_id     text        not null default '',
  operation_id text        not null default '',
  detail       jsonb       not null default '{}',
  created_at   timestamptz not null default now()
);
create index access_events_value_idx on protected.access_events (value_id, created_at);
create index access_events_blob_idx on protected.access_events (blob_id, created_at);
create trigger access_events_append_only
  before update or delete on protected.access_events
  for each row execute function protected.append_only();

-- Grant the protected role its access explicitly, on the tables that now exist.
-- The ALTER DEFAULT PRIVILEGES above only reaches tables the migrator creates
-- AFTER it ran and only when the migrator is the creating role; this explicit
-- grant covers this migration's tables regardless of which role applied it (the
-- production migrator, or a superuser in CI). Guarded by role existence, like
-- 0001's data grants, so a single-owner database is a no-op. The app role is
-- deliberately granted NOTHING here: absence of USAGE on the schema is the
-- isolation.
do $$
begin
  if exists (select 1 from pg_roles where rolname = 'shadwayd_protected') then
    execute 'grant usage on schema protected to shadwayd_protected';
    execute 'grant select, insert, update, delete on all tables in schema protected to shadwayd_protected';
    execute 'grant usage, select on all sequences in schema protected to shadwayd_protected';
    execute 'grant execute on function protected.append_only() to shadwayd_protected';
  end if;
end;
$$;
