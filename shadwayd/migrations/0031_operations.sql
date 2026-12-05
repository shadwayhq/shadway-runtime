-- Durable operations: the generic execution plane beneath an Action.
--
-- browser_runs (0015) prototyped a durable, leased, fenced, reconciled run for
-- one capability. This generalizes that machinery into a capability-agnostic
-- Operation: a long-lived execution (seconds to days) the runtime drives on a
-- task's behalf under live mandate authority, made of individually claimed,
-- authorized, dispatched, and reconciled Effects. Browser and phone both become
-- drivers over these tables; fax, mail, and document drafting will follow
-- without new schema.
--
-- Two invariants shape every column here, learned from the browser prototype:
--   1. The runtime owns bounds and authority snapshots; the model never chooses
--      its own budget, and an in-flight operation cannot be re-scoped except by
--      a live mandate amendment the driver pushes.
--   2. State advances only through validated transitions under the row lock, and
--      every mutation is either lease-fenced (loop drivers) or version-CAS'd
--      (event drivers, service calls). A stalled worker that lost its fence can
--      never dispatch another effect or clobber its successor.

-- ── operations ───────────────────────────────────────────────────────────────
-- One row per durable operation. id is the public handle (op_); execution_key is
-- the deterministic at-most-once claim key (exec:{task}:{wake}:{idx}), internal
-- only and never surfaced. status is the runtime-owned lifecycle validated by
-- the transition table in storage; phase is the driver's own free-text sub-state
-- (dialing, on_hold, navigating) with no runtime meaning. The authority
-- projection and bounds are claim-time snapshots refreshed only by an amendment
-- the driver applies. state_version is the optimistic-concurrency fence for
-- event-driver and service mutations; lease_token/lease_expires_at is the
-- ownership fence for loop drivers. Money is reserved on effect claim and
-- committed only on resolved-applied. Reservation, not consumption, is what
-- stops concurrent operations oversubscribing the mandate.
create table operations (
  id                    text        primary key check (id ~ '^op_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  execution_key         text        not null unique,
  org_id                text        not null references organizations (id),
  mode                  text        not null check (mode in ('live', 'test')),
  task_id               text        references tasks (task_id),
  mandate_id            text        references mandates (id),
  agent_id              text        references agents (id),
  kind                  text        not null,
  run_mode              text        not null check (run_mode in ('loop', 'event')),
  status                text        not null default 'queued' check (status in
                          ('queued', 'running', 'waiting_input', 'waiting_approval',
                           'paused', 'completed', 'failed', 'canceled', 'indeterminate')),
  phase                 text        not null default '',
  error_code            text        not null default '',
  objective             text        not null default '',
  progress_summary      text        not null default '',
  -- facts, outcome, evidence_refs are sub-agent/provider-authored: stored
  -- redacted and surfaced as untrusted to the parent planner.
  facts                 jsonb       not null default '[]',
  outcome               jsonb       not null default '{}',
  evidence_refs         jsonb       not null default '[]',
  -- Authority projection captured at claim time and refreshed by amendments.
  authority_version     text        not null default '',
  prohibitions          jsonb       not null default '[]',
  max_spend_minor       bigint      not null default 0,
  -- Runtime-owned bounds snapshot (per-driver shape); never model-chosen.
  bounds                jsonb       not null default '{}',
  -- Effect accounting. claimed/executed are counts; reserved/committed are money
  -- in minor units (see the effect graph). reserved is released on deny,
  -- not_applied, or terminal; committed rises only on resolved-applied.
  effects_claimed       int         not null default 0,
  effects_executed      int         not null default 0,
  spend_reserved_minor  bigint      not null default 0,
  spend_committed_minor bigint      not null default 0,
  -- Concurrency fences: state_version for CAS, lease_* for loop ownership.
  state_version         bigint      not null default 0,
  lease_token           text        not null default '',
  lease_expires_at      timestamptz,
  -- Reconciliation schedule for event drivers: the next adaptive poll, null when
  -- no poll is pending. deadline_at is the operation's own wall-clock ceiling.
  next_poll_at          timestamptz,
  deadline_at           timestamptz,
  cancel_requested_at   timestamptz,
  pause_requested_at    timestamptz,
  request_hash          text        not null default '',
  started_at            timestamptz,
  finished_at           timestamptz,
  created_at            timestamptz not null default now(),
  updated_at            timestamptz not null default now()
);
-- The loop-driver claim sweep: fresh and lease-expired loop work.
create index operations_claim_idx on operations (run_mode, status, lease_expires_at);
-- The event-driver reconciliation sweep: operations due for a poll.
create index operations_poll_idx on operations (next_poll_at)
  where status = 'running' and next_poll_at is not null;
-- A task's open operations, for the parent's per-wake snapshot batch.
create index operations_task_idx on operations (org_id, mode, task_id);
-- A mandate's operations, newest first, for the public list endpoint.
create index operations_mandate_idx on operations (mandate_id, created_at desc);

-- ── operation_events ─────────────────────────────────────────────────────────
-- The append-only truth of an operation; the operations row is its projection.
-- Every transition, effect, progress note, and need append a row here inside the
-- same transaction that advances the operation, so a crash can never leave the
-- projection ahead of the record. parent_wake marks the events the parent must
-- be woken for (terminal, needs, blocked; see the wake policy). The runner
-- delivery sweep routes any parent_wake row whose parent_wake_delivered_at is
-- null and stamps it, so wake delivery is a per-event ledger, not a single
-- flag on the operation. source_id dedupes provider-sourced events (a webhook
-- redelivery, a poll re-observing the same fact) within one operation.
create table operation_events (
  operation_id            text        not null references operations (id),
  seq                     bigint      not null,
  kind                    text        not null,
  data                    jsonb       not null default '{}',
  authority_version       text        not null default '',
  source_id               text,
  parent_wake             boolean     not null default false,
  parent_wake_delivered_at timestamptz,
  at                      timestamptz not null default now(),
  primary key (operation_id, seq)
);
-- Provider-event idempotency: one source_id per operation.
create unique index operation_events_source_idx on operation_events (operation_id, source_id)
  where source_id is not null;
-- The wake delivery sweep: undelivered parent wakes.
create index operation_events_wake_idx on operation_events (operation_id, seq)
  where parent_wake and parent_wake_delivered_at is null;

-- ── operation_effects ────────────────────────────────────────────────────────
-- One row per individually claimed interaction, claimed BEFORE dispatch. This
-- is the generalization of browser_run_steps. (operation_id, effect_index) is the
-- at-most-once key: an effect is authorized once, dispatched once, and an
-- interrupted or ambiguous dispatch is reconciled (never re-dispatched), an
-- honest 'unknown' left unknown. Claiming, not succeeding, consumes step budget;
-- money is reserved on claim of a spend-bearing effect (amount_minor) and
-- committed only when resolution is 'applied'. params holds redacted arguments;
-- raw keystrokes/secrets never rest here. need_id links an effect paused on a
-- human approval or input to the need that gates it.
create table operation_effects (
  operation_id      text        not null references operations (id),
  effect_index      int         not null,
  kind              text        not null default '',
  params            jsonb       not null default '{}',
  consequence       jsonb       not null default '{}',
  amount_minor      bigint      not null default 0,
  guard_verdict     text        not null default '',
  guard_reason      text        not null default '',
  need_id           text,
  authority_version text        not null default '',
  status            text        not null default 'claimed' check (status in
                      ('claimed', 'authorized', 'denied', 'dispatching',
                       'executed', 'indeterminate', 'resolved')),
  resolution        text        not null default '' check (resolution in
                      ('', 'applied', 'not_applied', 'unknown')),
  detail            jsonb       not null default '{}',
  error             text        not null default '',
  claimed_at        timestamptz not null default now(),
  dispatching_at    timestamptz,
  resolved_at       timestamptz,
  primary key (operation_id, effect_index)
);
-- The reconciliation scan: an operation's unresolved effects, newest first.
create index operation_effects_unresolved_idx on operation_effects (operation_id, effect_index desc)
  where status in ('claimed', 'authorized', 'dispatching', 'executed', 'indeterminate');

-- ── operation_needs ──────────────────────────────────────────────────────────
-- One open ask an operation is blocked on that only the parent (or a human via
-- the parent) can answer: an input, an approval of a pending effect, or a
-- commitment decision. At most one need is pending per operation at a time
-- (partial unique). A need carries its own expires_at independent of the
-- operation deadline, so a hold can time out (the runner expires it to a blocked
-- wake) without ending the operation. action_digest binds an approval to the
-- exact effect it authorizes, so a stale or redirected answer cannot apply to a
-- different effect. Secret answers ride the encrypted one-shot pattern in
-- operation_need_inputs (mirror of approval_inputs, delete-on-read); the
-- decision jsonb here holds only non-secret verdict metadata.
create table operation_needs (
  id            text        primary key check (id ~ '^ned_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  operation_id  text        not null references operations (id),
  kind          text        not null check (kind in ('approval', 'input', 'commitment')),
  status        text        not null default 'pending' check (status in
                  ('pending', 'answered', 'expired', 'canceled')),
  effect_index  int,
  question      text        not null default '',
  fields        jsonb       not null default '[]',
  action_digest text        not null default '',
  decision      jsonb       not null default '{}',
  requested_at  timestamptz not null default now(),
  expires_at    timestamptz,
  answered_at   timestamptz
);
create unique index operation_needs_one_pending_idx on operation_needs (operation_id)
  where status = 'pending';
create index operation_needs_expiry_idx on operation_needs (expires_at)
  where status = 'pending' and expires_at is not null;

-- ── operation_need_inputs ────────────────────────────────────────────────────
-- The encrypted one-shot answer to an input/commitment need (an OTP, an account
-- number). Sealed for the org, read exactly once by the resuming driver, then
-- deleted. This is the same delete-on-read discipline as approval_inputs, so a secret
-- the operation needed mid-flight never lingers at rest after it is consumed.
create table operation_need_inputs (
  need_id    text        primary key references operation_needs (id),
  ciphertext bytea       not null,
  created_at timestamptz not null default now()
);

-- ── operation_commands ───────────────────────────────────────────────────────
-- The provider-command outbox. A provider network call (stop-call,
-- update-live-call) must never run inside a state mutation: a retried mutation
-- closure would repeat the call, and a provider timeout would hold a transaction
-- open. So a mutation only ENQUEUES the desired command here; the runner sweep
-- executes it idempotently outside any transaction and records the result in a
-- fresh mutation. id is deterministic (op:kind:seq) so an enqueue is itself
-- idempotent; superseded lets a newer authority push retire a stale pending one.
create table operation_commands (
  id           text        primary key,
  operation_id text        not null references operations (id),
  kind         text        not null,
  payload      jsonb       not null default '{}',
  status       text        not null default 'pending' check (status in
                 ('pending', 'sent', 'failed', 'superseded')),
  attempts     int         not null default 0,
  last_error   text        not null default '',
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);
-- The command sweep: an operation's pending commands, oldest first.
create index operation_commands_pending_idx on operation_commands (operation_id, created_at)
  where status = 'pending';

-- ── mandate_usage ────────────────────────────────────────────────────────────
-- Mandate-scope reservation and fan-out counters, enforced with atomic
-- conditional updates in the same transaction as the effect/operation claim. A
-- per-operation CAS cannot enforce a mandate-wide spend cap: two concurrent
-- effects would each pass against a stale total. This row is the single point
-- where reserved + committed + a new amount is checked against the cap, and
-- where open_operations is checked against the fan-out cap. A zero-row
-- conditional update is the "insufficient" or "at cap" signal. Seeded lazily on
-- first claim.
create table mandate_usage (
  mandate_id      text        primary key references mandates (id),
  reserved_minor  bigint      not null default 0,
  committed_minor bigint      not null default 0,
  open_operations int         not null default 0,
  updated_at      timestamptz not null default now()
);

-- The new runtime drives operations by their own id; browser_runs keeps its
-- legacy operation_id (the deterministic execution key ClaimBrowserRun replays
-- against) untouched while both runners coexist, and gains a nullable link to
-- the operation row the new runtime owns. The legacy runner's lease query filters
-- root_operation_id is null so exactly one runner drives any given run. A later
-- migration, once the legacy runner is gone, renames the columns and drops the
-- unused lease/status bookkeeping.
alter table browser_runs add column root_operation_id text references operations (id);
