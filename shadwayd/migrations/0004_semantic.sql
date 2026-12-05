-- The semantic layer: a mandate's durable memory of what it has learned and
-- promised. This is deliberately separate from a task's replay state. A task is
-- execution machinery; this is what the work MEANS, and it is where the model
-- should reason from — never from a raw execution checkpoint.
--
-- The load-bearing rule: a capability may only ever ASSERT a fact. A fact
-- becomes verified only through a verification row backed by evidence. So the
-- distinction between "the API said it worked" and "the thing is actually true"
-- is kept in the schema, not left to trust.
--
-- Every row is scoped to (org, mode, mandate) and carries where it came from.

-- ── counterparties ───────────────────────────────────────────────────────────
-- A person or organization the mandate deals with, and how to reach them.
create table counterparties (
  id           text        primary key check (id ~ '^cpt_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  mandate_id   text        not null references mandates (id),
  display_name text        not null default '',
  kind         text        not null default 'unknown' check (kind in ('person', 'organization', 'unknown')),
  -- e.g. [{"type":"email","value":"..."}]. How the mandate has reached them.
  channels     jsonb       not null default '[]',
  actor_id     text        references actors (id),
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);
create index counterparties_mandate_idx on counterparties (mandate_id);

-- ── evidence ─────────────────────────────────────────────────────────────────
-- An artifact that backs what the mandate believes: an email, a recording, an
-- API response, a screenshot. Append-only. source is a human-readable note of
-- where it came from; content_ref points at where the bytes are stored, never a
-- credentialed URL — a short-lived access URL is minted at read time instead.
create table evidence (
  id           text        primary key check (id ~ '^evd_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  mandate_id   text        not null references mandates (id),
  type         text        not null check (type in ('document', 'email', 'recording', 'api_response', 'webpage', 'image', 'other')),
  title        text        not null check (length(title) between 1 and 500),
  content_type text        not null default '',
  size_bytes   bigint      check (size_bytes >= 0),
  sha256       text        check (sha256 ~ '^[a-f0-9]{64}$'),
  source       text        not null default '',
  content_ref  text,
  produced_by  text        not null check (produced_by in ('execution', 'ingress', 'human')),
  created_at   timestamptz not null default now()
);
create index evidence_mandate_idx on evidence (mandate_id, created_at desc);
create trigger evidence_append_only
  before update or delete on evidence
  for each row execute function append_only();

-- ── facts ────────────────────────────────────────────────────────────────────
-- A single thing the mandate believes about the world, by key. status starts at
-- asserted and only becomes verified through a verification. A superseded fact
-- points at the one that replaced it, so history is kept.
create table facts (
  id            text        primary key check (id ~ '^fct_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id        text        not null references organizations (id),
  mode          text        not null check (mode in ('live', 'test')),
  mandate_id    text        not null references mandates (id),
  key           text        not null,
  value         jsonb       not null,
  status        text        not null default 'asserted' check (status in ('asserted', 'verified', 'stale', 'conflicted')),
  -- Provenance is required: nothing enters as a bare belief.
  source_kind   text        not null check (source_kind in ('execution', 'event', 'evidence', 'verification', 'planner')),
  source_ref    text        not null default '',
  observed_at   timestamptz not null,
  superseded_by text        references facts (id),
  created_at    timestamptz not null default now()
);
create index facts_mandate_key_idx on facts (mandate_id, key);

-- ── assertions ───────────────────────────────────────────────────────────────
-- A claim made by some party (a counterparty said X; the model inferred Y). A
-- claim is not a fact until verified.
create table assertions (
  id               text        primary key check (id ~ '^asr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  mandate_id       text        not null references mandates (id),
  statement        text        not null,
  asserted_by_kind text        not null check (asserted_by_kind in ('counterparty', 'model', 'human', 'actor')),
  asserted_by_ref  text        not null default '',
  status           text        not null default 'open' check (status in ('open', 'verified', 'refuted')),
  evidence_ids     text[]      not null default '{}',
  created_at       timestamptz not null default now()
);
create index assertions_mandate_idx on assertions (mandate_id, created_at desc);

-- ── verifications ────────────────────────────────────────────────────────────
-- A check the mandate performed on a fact, assertion, or commitment, and what it
-- found. Append-only: a verification is a historical event. This is the only
-- thing that can turn a claim into a verified fact.
create table verifications (
  id           text        primary key check (id ~ '^vrf_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  mandate_id   text        not null references mandates (id),
  subject_kind text        not null check (subject_kind in ('fact', 'assertion', 'commitment')),
  subject_id   text        not null,
  method       text        not null check (method in ('read_after_write', 'authoritative_source', 'independent', 'human')),
  outcome      text        not null check (outcome in ('confirmed', 'refuted', 'unknown')),
  evidence_ids text[]      not null default '{}',
  at           timestamptz not null,
  created_at   timestamptz not null default now()
);
create index verifications_subject_idx on verifications (mandate_id, subject_kind, subject_id);
create trigger verifications_append_only
  before update or delete on verifications
  for each row execute function append_only();

-- ── conflicts ────────────────────────────────────────────────────────────────
-- Two verified values for the same fact that disagree. Kept whole (both sides)
-- until resolved, rather than silently overwriting one with the other.
create table conflicts (
  id             text        primary key check (id ~ '^cfl_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id         text        not null references organizations (id),
  mode           text        not null check (mode in ('live', 'test')),
  mandate_id     text        not null references mandates (id),
  fact_key       text        not null,
  left_value     jsonb       not null,
  right_value    jsonb       not null,
  left_source    text        not null default '',
  right_source   text        not null default '',
  resolution     text        not null default 'open' check (resolution in ('open', 'resolved')),
  resolved_value jsonb,
  created_at     timestamptz not null default now(),
  updated_at     timestamptz not null default now()
);
create index conflicts_mandate_idx on conflicts (mandate_id, resolution);

-- ── commitments ──────────────────────────────────────────────────────────────
-- A promise the mandate made or received that still binds future behavior. party
-- is an actor (matching the public model); the internal counterparty link is
-- reconciled later.
create table commitments (
  id             text        primary key check (id ~ '^cmt_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id         text        not null references organizations (id),
  mode           text        not null check (mode in ('live', 'test')),
  mandate_id     text        not null references mandates (id),
  direction      text        not null check (direction in ('made', 'received')),
  description    text        not null check (length(description) between 1 and 5000),
  party_actor_id text        references actors (id),
  status         text        not null default 'active' check (status in ('active', 'fulfilled', 'breached', 'released', 'canceled')),
  due_at         timestamptz,
  evidence_ids   text[]      not null default '{}',
  created_by     text        not null references actors (id),
  created_at     timestamptz not null default now(),
  updated_at     timestamptz not null default now()
);
create index commitments_mandate_idx on commitments (mandate_id, status);

-- ── reasoning_episodes ───────────────────────────────────────────────────────
-- One record per reasoning step: what the model was shown and what it decided.
-- Schema now, populated when the context compiler is wired; it gives later
-- observability and training a trustworthy place to read from.
create table reasoning_episodes (
  id               text        primary key check (id ~ '^rse_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  mandate_id       text        not null references mandates (id),
  task_id          text        references tasks (task_id),
  wake             integer     not null default 0 check (wake >= 0),
  trigger          text        not null default '',
  compiled_context jsonb,
  plan_summary     text        not null default '',
  at               timestamptz not null,
  created_at       timestamptz not null default now()
);
create index reasoning_episodes_mandate_idx on reasoning_episodes (mandate_id, at);
