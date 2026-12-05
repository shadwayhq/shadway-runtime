-- Admission control: the platform's authoritative Allow / Deny / Defer state.
--
-- Mandate authority (capability and rate limits) already lives in the gateway
-- with exact rolling-window enforcement and is untouched here. These tables are
-- the other three limit categories the platform owns: purchased quota already in
-- entitlements, plus the two this subsystem adds, platform rate control and
-- capacity/concurrency. One authoritative decision is made per scarce operation,
-- atomically, against these rows. Anything in process memory is soft protection
-- that may over-admit and is never contractual, so nothing here depends on it.
--
-- The strict-semaphore choice below is the load-bearing correctness decision.
-- browser_runs leases with a count-under-cap read plus SKIP LOCKED, which two
-- concurrent sweepers can slip past the cap. mandate_usage.open_operations
-- instead gates on a conditional UPDATE under the row lock, which cannot
-- over-admit. admission_capacity follows mandate_usage, not browser_runs.

-- ── admission_policy_revisions ───────────────────────────────────────────────
-- Append-only history of effective policy. Each row is one immutable snapshot of
-- all layers (platform, allocation, customer) for an org and mode, so any
-- policy_id a decision recorded is always reconstructible exactly as it was. The
-- canonical_hash lets an unchanged re-publish be recognized rather than stored
-- twice. epoch is monotonic per (org, mode); the current one is named by
-- admission_policy_current.
create table admission_policy_revisions (
  policy_id      text        primary key,
  org_id         text        not null,
  mode           text        not null,
  epoch          bigint      not null,
  document       jsonb       not null,
  canonical_hash text        not null,
  actor          text        not null,
  reason         text        not null default '',
  created_at     timestamptz not null default now(),
  unique (org_id, mode, epoch)
);

-- ── admission_policy_current ─────────────────────────────────────────────────
-- The single current-epoch pointer per (org, mode). The admission transaction
-- reads this to verify a cached policy's epoch is still current, so an urgent
-- decrease binds inside the transaction even before the ~30s resolver cache
-- expires. Absent row means "no configured policy": platform defaults apply.
create table admission_policy_current (
  org_id     text        not null,
  mode       text        not null,
  epoch      bigint      not null,
  policy_id  text        not null references admission_policy_revisions (policy_id),
  updated_at timestamptz not null default now(),
  primary key (org_id, mode)
);

-- ── admission_rate_state ─────────────────────────────────────────────────────
-- One narrow row per (rule, scope) holding the GCRA theoretical arrival time.
-- Locked FOR UPDATE, read, and written back inside the admission transaction, so
-- burst has a rigorous meaning and there is no history to sum. A missing row is
-- an empty bucket (full burst available), so rows are created lazily on first
-- charge and never need seeding. Unrelated scopes never share a row, so ordinary
-- traffic does not serialize; only genuine competitors for the same limit do.
create table admission_rate_state (
  rule_id    text        not null,
  scope_kind text        not null,
  scope_id   text        not null,
  tat        timestamptz not null,
  updated_at timestamptz not null default now(),
  primary key (rule_id, scope_kind, scope_id)
);

-- ── admission_capacity ───────────────────────────────────────────────────────
-- The strict concurrency counter, one row per (rule, scope). in_use is the live
-- occupancy; the cap is supplied by the effective policy at decision time, not
-- stored, so a policy change takes effect on the next acquire without a data
-- migration. Acquire locks this row and runs a conditional UPDATE
-- (in_use < cap ? in_use + 1 : refuse), the mandate_usage pattern that cannot
-- over-admit. Release decrements under the same lock, floored at zero.
create table admission_capacity (
  rule_id    text        not null,
  scope_kind text        not null,
  scope_id   text        not null,
  in_use     integer     not null default 0 check (in_use >= 0),
  updated_at timestamptz not null default now(),
  primary key (rule_id, scope_kind, scope_id)
);

-- ── admission_leases ─────────────────────────────────────────────────────────
-- One row per live lease against a capacity pool. A lease's lifetime tracks
-- actual occupancy of the scarce resource, not effect bookkeeping: class says
-- which. request leases are held only across a provider transport call; session
-- leases span a durable session (a browser session, a phone call); workflow
-- leases follow an operation's lifecycle. A holder acquiring the same scope twice
-- is idempotent (the unique below), so a replay does not double-count. expires_at
-- plus a TTL reaper backstops a holder that died without releasing, restoring
-- capacity under the same row lock.
create table admission_leases (
  lease_id   text        primary key,
  rule_id    text        not null,
  scope_kind text        not null,
  scope_id   text        not null,
  holder     text        not null,
  class      text        not null check (class in ('request', 'session', 'workflow')),
  expires_at timestamptz not null,
  created_at timestamptz not null default now(),
  unique (rule_id, scope_kind, scope_id, holder)
);

create index admission_leases_reap on admission_leases (expires_at);
create index admission_leases_scope on admission_leases (rule_id, scope_kind, scope_id);

-- ── admission_reservations ───────────────────────────────────────────────────
-- The idempotent record that one operation charged one rule at one scope. A
-- single operation legitimately charges several rules at once (an org rate, the
-- specific key's rate, a provider-account capacity), so the key is the full
-- (operation, rule, scope). ON CONFLICT DO NOTHING makes a replay a no-op, so a
-- DBOS re-execution of an already-admitted operation never charges twice. Mirrors
-- usage_records.
create table admission_reservations (
  operation_id text        not null,
  rule_id      text        not null,
  scope_kind   text        not null,
  scope_id     text        not null,
  units        bigint      not null,
  created_at   timestamptz not null default now(),
  primary key (operation_id, rule_id, scope_kind, scope_id)
);

-- ── admission_waits ──────────────────────────────────────────────────────────
-- The waiter registry: one row per operation currently deferred by admission.
-- Written when a Defer parks a workflow, deleted when it resumes. It is the
-- authoritative record a capacity or policy change consults to find and wake
-- affected waiters; LISTEN/NOTIFY is only the fast signal, and the wait's own
-- timeout is the durable fallback if a notification is lost. retry_at is when the
-- timeout fires; the scope index is how a freed resource finds who to wake.
create table admission_waits (
  operation_id text        primary key,
  workflow_id  text        not null,
  org_id       text        not null,
  mode         text        not null,
  rule_id      text        not null,
  scope_kind   text        not null,
  scope_id     text        not null,
  resource     text        not null,
  retry_at     timestamptz not null,
  created_at   timestamptz not null default now()
);

create index admission_waits_wake on admission_waits (rule_id, scope_kind, scope_id);
create index admission_waits_retry on admission_waits (retry_at);
