-- Browser execution: the storage the Steel-backed browser provider and the
-- shadwayd browser runner need to run managed computer use end to end. Unlike
-- phone, the vendor session is ephemeral compute — nothing here is a managed
-- resource. A browser.run claim durably creates one run; the runner leases it,
-- drives the observe→reason→act loop, and checkpoints every computer action as
-- a claimed step so a crash or an ambiguous outcome is reconciled by
-- re-observation, never by re-dispatching a non-idempotent mouse/keyboard act.
--
-- The addon ('browser') already exists from 0012; browser needs no resource
-- type, so this migration adds only the run and step tables.

-- ── browser_runs ─────────────────────────────────────────────────────────────
-- One row per browser.run effect, keyed by the loop's stable operation id (the
-- store-backed at-most-once claim; the brn_ id is the public run handle). The
-- authority projection and runtime bounds are claim-time snapshots: the model
-- never chooses its own budget, and a later agent edit cannot re-scope an
-- in-flight run (live mandate cancellation still binds through the runner's
-- task guard). The lease is fenced ownership, not advisory: every runner-owned
-- mutation carries the lease token, so a worker that lost its lease mid-flight
-- cannot dispatch another act or overwrite its successor's state.
create table browser_runs (
  operation_id        text        primary key,
  id                  text        not null check (id ~ '^brn_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id              text        not null references organizations (id),
  mode                text        not null check (mode in ('live', 'test')),
  task_id             text        references tasks (task_id),
  agent_id            text        references agents (id),
  status              text        not null default 'queued' check (status in
                        ('queued', 'starting', 'running', 'waiting_input',
                         'completed', 'failed', 'canceled', 'indeterminate')),
  error_code          text        not null default '',
  objective           text        not null default '',
  start_url           text        not null default '',
  -- current_url and result_summary are web-derived / sub-agent-authored: stored
  -- sanitized (no query strings or fragments) and surfaced as untrusted.
  current_url         text        not null default '',
  result_summary      text        not null default '',
  -- Authority projection captured from Execution.Authority at claim time.
  prohibitions        jsonb       not null default '[]',
  max_spend_minor     bigint      not null default 0,
  -- Runtime-owned bounds snapshot; never model-chosen.
  max_steps           int         not null default 0,
  max_minutes         int         not null default 0,
  allowed_domains     jsonb       not null default '[]',
  viewport_width      int         not null default 0,
  viewport_height     int         not null default 0,
  -- The reasoning model driving this run, resolved from the pinned agent
  -- revision's capability_config (or the deployment default) at claim time.
  model               text        not null default '',
  steps_taken         int         not null default 0,
  provider_session_id text        not null default '',
  -- Provider-retained replay reference (internal only; the public surface says
  -- replay_available, never the vendor URL — provider retention is not a
  -- Shadway audit guarantee).
  session_replay_ref  text        not null default '',
  session_seconds     int         not null default 0,
  request_hash        text        not null default '',
  lease_token         text        not null default '',
  lease_expires_at    timestamptz,
  cancel_requested_at timestamptz,
  -- Terminal signal bookkeeping: null until the run's task-wake signal has been
  -- routed, so a crash between settle and wake is retried on the next sweep.
  wake_emitted_at     timestamptz,
  started_at          timestamptz,
  finished_at         timestamptz,
  created_at          timestamptz not null default now(),
  updated_at          timestamptz not null default now()
);
create unique index browser_runs_public_id_idx on browser_runs (id);
-- One run owns one Steel session: unique where set.
create unique index browser_runs_session_idx on browser_runs (provider_session_id)
  where provider_session_id <> '';
create index browser_runs_task_idx on browser_runs (org_id, mode, task_id);
-- The runner's sweep: fresh work, lease-expired in-flight work, and settled
-- runs whose wake signal has not been emitted.
create index browser_runs_claim_idx on browser_runs (status, lease_expires_at, wake_emitted_at);
-- The per-org in-flight count backing the tenant concurrency cap.
create index browser_runs_inflight_idx on browser_runs (org_id, mode)
  where status in ('starting', 'running');

-- ── browser_run_steps ────────────────────────────────────────────────────────
-- One row per proposed computer action, claimed BEFORE dispatch — the browser
-- analogue of effect_intents. (run_operation_id, step_index) is the at-most-once
-- key: a step is never dispatched twice; an interrupted or ambiguous step is
-- settled by a reconciliation observation whose verdict is recorded, and an
-- honest 'unknown' stays unknown rather than being marked applied. Claiming, not
-- succeeding, is what consumes the run's step budget, so a stream of definitive
-- errors cannot dodge the cap. action_params holds redacted arguments (typed
-- text becomes {length, sha256, classification}; URLs are stored sanitized) —
-- raw keystrokes never rest here.
create table browser_run_steps (
  run_operation_id  text        not null references browser_runs (operation_id),
  step_index        int         not null,
  status            text        not null default 'claimed' check (status in
                      ('claimed', 'executed', 'resolved', 'indeterminate')),
  resolution        text        not null default '' check (resolution in
                      ('', 'applied', 'not_applied', 'unknown')),
  action_kind       text        not null default '',
  action_params     jsonb       not null default '{}',
  model_rationale   text        not null default '',
  url_before        text        not null default '',
  url_after         text        not null default '',
  -- The mandate authority version this step acted under, refreshed from the
  -- task guard before the claim.
  authority_version text        not null default '',
  error             text        not null default '',
  claimed_at        timestamptz not null default now(),
  resolved_at       timestamptz,
  primary key (run_operation_id, step_index)
);
-- The reconciliation scan: a run's unresolved steps, newest first.
create index browser_run_steps_unresolved_idx on browser_run_steps (run_operation_id, step_index desc)
  where status in ('claimed', 'executed', 'indeterminate');
