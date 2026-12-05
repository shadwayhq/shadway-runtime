-- The durable state of a recipe firing: which pinned revision it runs, the
-- inputs it started with, and a journal of every step it has taken.
--
-- A firing runs as an operation (kind "recipe") on the operation runner, so it
-- inherits the lease, the fence, the effect ledger, and needs. What the runner
-- does not know is where in the graph a firing stands. The journal records
-- each step's result in walk order; a driver that takes over after a crash
-- replays the recorded steps instead of repeating them and continues live
-- from the first unrecorded one. Writes are journaled only once their effect
-- has settled, and the effect row (claimed before dispatch) is what stops a
-- write from being dispatched twice.

-- ── recipe_firings ───────────────────────────────────────────────────────────
create table recipe_firings (
  operation_id           text        primary key references operations (id),
  org_id                 text        not null references organizations (id),
  mode                   text        not null check (mode in ('live', 'test')),
  capability_id          text        not null references capabilities (id),
  capability_revision_id text        not null references capability_revisions (id),
  capability_name        text        not null,
  inputs                 jsonb       not null default '{}',
  -- What the firing returned (its Output steps), set when it completes.
  outputs                jsonb,
  -- The records this firing wrote, as (connector, object, id) triples, so a
  -- trigger can recognise its own echo and not fire itself again.
  written                jsonb       not null default '[]',
  created_at             timestamptz not null default now()
);
create index recipe_firings_revision_idx on recipe_firings (capability_revision_id);

-- ── recipe_firing_steps ──────────────────────────────────────────────────────
-- One row per step a firing took, in walk order. seq is the step's position in
-- the deterministic walk: the same graph over the same recorded results always
-- reaches the same step at the same seq, which is what makes replay exact.
-- scope names the loop iteration a step ran in ("each[3]"), for the run
-- overlay. Rows are immutable once written.
create table recipe_firing_steps (
  operation_id text        not null references operations (id),
  seq          integer     not null check (seq >= 1),
  node_id      text        not null,
  scope        text        not null default '',
  kind         text        not null check (kind in ('step', 'write', 'wait', 'ask', 'child')),
  output       jsonb       not null default '{}',
  error_code   text        not null default '',
  effect_index integer,
  created_at   timestamptz not null default now(),
  primary key (operation_id, seq)
);
create trigger recipe_firing_steps_append_only
  before update or delete on recipe_firing_steps
  for each row execute function append_only();
