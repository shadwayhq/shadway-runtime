-- Agents and capabilities, each kept as a mutable head plus an append-only
-- history of revisions.
--
-- Why revisions: a mandate can run for weeks. If someone edits an agent's
-- instructions or model on day 11, the running mandate must not silently change,
-- and six months later we must still be able to say exactly what the agent was
-- when it acted. So a mandate pins the specific revision it started with (see the
-- mandates migration), and the head is only the current default for new work.
--
-- A material change writes a new revision row and bumps the head's
-- current_revision; the head's own columns always mirror its current revision.
-- Revisions are append-only: history is never rewritten.

-- ── agents ───────────────────────────────────────────────────────────────────
-- The current definition of a reusable reasoning configuration.
create table agents (
  id               text        primary key check (id ~ '^agt_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  name             text        not null check (length(name) between 1 and 120),
  -- Provider-qualified, e.g. "anthropic/claude-...". The service maps the
  -- provider half to a model driver; it never hard-codes a vendor.
  model            text        not null check (length(model) between 1 and 200),
  instructions     text        not null default '',
  capabilities     text[]      not null default '{}',
  status           text        not null default 'active' check (status in ('active', 'disabled')),
  actor_id         text        references actors (id),
  current_revision integer     not null default 1 check (current_revision >= 1),
  metadata         jsonb       not null default '{}',
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now()
);
create index agents_org_idx on agents (org_id, mode, created_at desc);

-- The immutable snapshot a mandate pins. One row per (agent, revision).
create table agent_revisions (
  id           text        primary key check (id ~ '^agr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  agent_id     text        not null references agents (id),
  revision     integer     not null check (revision >= 1),
  name         text        not null,
  model        text        not null,
  instructions text        not null default '',
  capabilities text[]      not null default '{}',
  created_at   timestamptz not null default now(),
  unique (agent_id, revision)
);
create trigger agent_revisions_append_only
  before update or delete on agent_revisions
  for each row execute function append_only();

-- ── capabilities ─────────────────────────────────────────────────────────────
-- A typed action available to agents. The head carries identity and the two
-- things that change without a new contract: status and execution_mode.
-- execution_mode is set by the service (available when something can run it,
-- unavailable otherwise) — a mandate that needs an unavailable capability is
-- refused up front. A breaking change to the schema is a NEW capability, never a
-- new revision; a revision only captures documentation-level changes.
create table capabilities (
  id               text        primary key check (id ~ '^cap_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  name             text        not null check (name ~ '^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$'),
  status           text        not null default 'active' check (status in ('active', 'disabled')),
  execution_mode   text        not null default 'unavailable' check (execution_mode in ('available', 'unavailable')),
  built_in         boolean     not null default false,
  current_revision integer     not null default 1 check (current_revision >= 1),
  metadata         jsonb       not null default '{}',
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now(),
  unique (org_id, mode, name)
);

-- The immutable snapshot a mandate pins: the full typed contract plus a hash of
-- the input/output schema, so a mandate reproduces exactly what the agent saw.
create table capability_revisions (
  id            text        primary key check (id ~ '^cpr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  capability_id text        not null references capabilities (id),
  revision      integer     not null check (revision >= 1),
  description   text        not null check (length(description) between 1 and 2000),
  risk          text        not null check (risk in ('none', 'communications', 'financial', 'legal', 'physical', 'custom')),
  effect        text        not null check (effect in ('read', 'write', 'irreversible')),
  input_schema  jsonb       not null,
  output_schema jsonb       not null,
  authorize     jsonb       not null default '{}',
  verify        text        not null check (verify in ('none', 'read_after_write', 'authoritative_source', 'human')),
  idempotency   text        not null check (idempotency in ('native', 'keyed', 'reconcilable', 'none')),
  -- SHA-256 (hex) of the input and output schemas, so a breaking schema change
  -- is detectable and can be required to be a new capability.
  schema_hash   text        not null check (schema_hash ~ '^[a-f0-9]{64}$'),
  created_at    timestamptz not null default now(),
  unique (capability_id, revision)
);
create trigger capability_revisions_append_only
  before update or delete on capability_revisions
  for each row execute function append_only();
