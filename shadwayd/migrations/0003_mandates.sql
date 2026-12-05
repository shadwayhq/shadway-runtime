-- Mandates and the machinery that runs them: the durable unit of responsibility
-- (mandates), its append-only authority history (authority versions and
-- amendments), the execution runs that carry it out (tasks), and the
-- tamper-evident audit chain (ledger entries).
--
-- The important separation: a mandate is what the work MEANS and is the durable
-- thing; a task is one execution run of it and is disposable machinery. A
-- mandate paused on Wednesday and resumed Friday is the same mandate across two
-- tasks. The ledger chain is kept continuous across those runs (each run's first
-- entry links the previous run's last hash), so a mandate has one unbroken,
-- verifiable history even though its execution came in episodes.
--
-- Every row carries org_id and mode, so every read is tenant- and
-- mode-scoped without relying on a join to stay safe.

-- ── mandates ─────────────────────────────────────────────────────────────────
-- The durable delegated objective. status is owned by the service and moved only
-- by commands and by the run itself, never assigned by a client. pause_kind
-- records why it paused: manual (a pause command) can be resumed; system (an
-- approval or input timed out) is also resumable. pause_requested is the flag the
-- run checks at its next safe point to stop without losing work.
--
-- The pins make a long run reproducible: the exact agent revision, the exact
-- capability revisions, and a fingerprint of the planner configuration in force
-- when the mandate started.
create table mandates (
  id                    text        primary key check (id ~ '^mnd_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id                text        not null references organizations (id),
  mode                  text        not null check (mode in ('live', 'test')),
  agent_id              text        not null references agents (id),
  agent_revision_id     text        not null references agent_revisions (id),
  capability_revision_ids text[]    not null default '{}',
  planner_revision      text        not null default '',
  objective             text        not null check (length(objective) between 1 and 10000),
  status                text        not null default 'created'
                          check (status in ('created', 'working', 'waiting_external', 'needs_approval',
                                            'paused', 'completed', 'canceled', 'failed', 'expired')),
  pause_kind            text        check (pause_kind in ('manual', 'system')),
  pause_requested       boolean     not null default false,
  current_summary       text        not null default '',
  waiting_on            text,
  -- Points at the open approval, if any. Soft pointer (no FK) because approvals
  -- are created in a later migration and reference back to the mandate.
  current_approval_id   text,
  authority_version     integer     not null default 1 check (authority_version >= 1),
  deadline              timestamptz,
  expires_at            timestamptz,
  created_by            text        not null references actors (id),
  guidance              text[]      not null default '{}',
  metadata              jsonb       not null default '{}',
  created_at            timestamptz not null default now(),
  updated_at            timestamptz not null default now()
);
create index mandates_list_idx on mandates (org_id, mode, created_at desc);
create index mandates_status_idx on mandates (org_id, mode, status);

-- ── mandate_authority_versions ───────────────────────────────────────────────
-- The append-only history of a mandate's authority. Version 1 is created with
-- the mandate; each amendment adds a version. signed_document is the runtime
-- mandate signed with Ed25519 and is the source of truth — it is re-verified on
-- read, so a stored authority that cannot be proven genuine is refused. The
-- broken-out authority column is a convenience projection, never the truth.
create table mandate_authority_versions (
  mandate_id      text        not null references mandates (id),
  version         integer     not null check (version >= 1),
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  authority       jsonb       not null,
  signed_document jsonb       not null,
  -- Null for version 1 (created with the mandate); set for every amendment.
  amendment_id    text,
  created_by      text        not null references actors (id),
  created_at      timestamptz not null default now(),
  primary key (mandate_id, version)
);
create trigger mandate_authority_versions_append_only
  before update or delete on mandate_authority_versions
  for each row execute function append_only();

-- ── amendments ───────────────────────────────────────────────────────────────
-- An immutable change of authority. Full replacement: authority is the whole new
-- authority, not a patch. previous_authority is not stored; it is version-1 in
-- mandate_authority_versions. Concurrency is guarded at write time: a client must
-- pass the version it is changing, and a stale change is rejected — that check
-- lives in the service, but the (mandate_id, version) key makes a duplicate
-- version physically impossible.
create table amendments (
  id            text        primary key check (id ~ '^amd_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  mandate_id    text        not null references mandates (id),
  version       integer     not null check (version >= 2),
  org_id        text        not null references organizations (id),
  mode          text        not null check (mode in ('live', 'test')),
  authority     jsonb       not null,
  reason        text        not null check (length(reason) between 1 and 2000),
  authorized_by text        not null references actors (id),
  effective_at  timestamptz not null default now(),
  unique (mandate_id, version)
);
create trigger amendments_append_only
  before update or delete on amendments
  for each row execute function append_only();

-- ── tasks ────────────────────────────────────────────────────────────────────
-- One execution run of a mandate. task_id equals the DBOS workflow id: the
-- mandate id for the first run, and mandate_id + "/r" + n for a run started by a
-- resume. state is the run's replay checkpoint (the runtime's agent.State) and
-- is NOT the durable memory of the work — that lives in the semantic tables and
-- the ledger. The run rebuilds state by replay; state is written only so outside
-- observers can see progress.
create table tasks (
  task_id        text        primary key,
  mandate_id     text        not null references mandates (id),
  org_id         text        not null references organizations (id),
  mode           text        not null check (mode in ('live', 'test')),
  run            integer     not null check (run >= 1),
  state          jsonb       not null default '{}',
  runtime_status text        not null default 'running',
  updated_at     timestamptz not null default now(),
  unique (mandate_id, run)
);

-- ── ledger_entries ───────────────────────────────────────────────────────────
-- The append-only, hash-chained audit record: one entry per governed action,
-- with the mandate authority it was judged against, the decision, and where the
-- result lives. seq is per task and gap-free from 1. The chain is kept CONTINUOUS
-- across a mandate's runs: a resumed run's first entry sets prev_hash to the
-- previous run's last hash, so the whole mandate verifies as one chain. The
-- timestamp is truncated to microseconds before hashing (done by the recorder),
-- so a database round-trip does not break the chain.
create table ledger_entries (
  task_id      text        not null references tasks (task_id),
  seq          bigint      not null check (seq >= 1),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  operation_id text        not null,
  kind         text        not null default 'action.executed'
                 check (kind in ('action.executed', 'action.reconciled')),
  action       jsonb       not null,
  decision     jsonb       not null,
  observation  jsonb,
  result_ref   text,
  at           timestamptz not null,
  prev_hash    text,
  hash         text        not null,
  primary key (task_id, seq),
  -- The idempotency anchor: re-recording the same operation is a no-op, not a
  -- second audit row.
  unique (task_id, operation_id)
);
create trigger ledger_entries_append_only
  before update or delete on ledger_entries
  for each row execute function append_only();
