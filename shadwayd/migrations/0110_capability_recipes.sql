-- Custom actions and automations built from a recipe graph.
--
-- A capability revision already pins the contract a mandate acts under. A
-- custom action or automation adds what it does: the recipe graph and its
-- hash. The graph is immutable with the revision (the append-only trigger
-- still guards every row), so an in-flight firing keeps the exact graph it
-- started with while a later edit publishes a new revision beside it.
--
-- kind says what the revision publishes: an action an agent or recipe calls,
-- or an automation a trigger fires. A capability keeps one kind for life; the
-- service enforces that, because it is a property of the head that only the
-- revisions carry.
alter table capability_revisions
  add column kind text not null default 'action' check (kind in ('action', 'automation')),
  add column graph jsonb,
  add column graph_hash text check (graph_hash ~ '^[a-f0-9]{64}$'),
  add column created_by text references actors (id),
  add constraint capability_revisions_graph_pair check ((graph is null) = (graph_hash is null));

-- Capabilities are never deleted while anything could still point at them: a
-- mandate pins revision ids, and other recipes name them. Archiving takes a
-- capability out of new use and leaves every pin working.
alter table capabilities drop constraint capabilities_status_check;
alter table capabilities
  add constraint capabilities_status_check check (status in ('active', 'disabled', 'archived')),
  add column archived_at timestamptz,
  add constraint capabilities_archived_at check ((status = 'archived') = (archived_at is not null));

-- ── capability_drafts ────────────────────────────────────────────────────────
-- The mutable working copy a builder edits, by chat or on the canvas. A draft
-- is never pinnable: nothing references it, and publishing copies it into an
-- immutable revision. capability_id and expected_revision are set once the
-- draft is based on a published capability; publishing then fails if someone
-- else published in between. version orders edits, so a stale autosave cannot
-- overwrite a newer one.
create table capability_drafts (
  id                text        primary key check (id ~ '^cdr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id            text        not null references organizations (id),
  mode              text        not null check (mode in ('live', 'test')),
  capability_id     text        references capabilities (id),
  expected_revision integer     check (expected_revision >= 1),
  name              text        not null check (name ~ '^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$'),
  kind              text        not null check (kind in ('action', 'automation')),
  description       text        not null default '' check (length(description) <= 2000),
  graph             jsonb       not null default '{"nodes": [], "edges": []}',
  version           integer     not null default 1 check (version >= 1),
  created_by        text        references actors (id),
  created_at        timestamptz not null default now(),
  updated_at        timestamptz not null default now(),
  check ((capability_id is null) = (expected_revision is null))
);
create index capability_drafts_list_idx on capability_drafts (org_id, mode, created_at desc, id desc);
create index capability_drafts_capability_idx on capability_drafts (capability_id) where capability_id is not null;
