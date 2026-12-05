-- Operation invocations: the actions an already-running operation performs.
--
-- The commit gate (0031 operation_effects, keyed by a provider tool-call id)
-- proved that a live operation can propose one governed act mid-flight. This
-- generalizes that from a single verbal-commitment special case into the durable
-- record of ANY ordinary Shadway action a live operation invokes while it runs:
-- an inline lookup, a guarded external effect, or the placement of a child
-- operation. A live phone call is the first driver over these rows; live chat,
-- meetings, and interactive browser sessions follow without new schema.
--
-- The row is a durable work item, not just an audit trail. An invocation is
-- claimed the instant a provider tool call arrives, then a leased worker owns its
-- execution — never the HTTP request that delivered it. So this table carries the
-- same lease/attempt bookkeeping the operations table does: one execution owner,
-- crash-safe takeover, and deterministic redrive.
--
-- Two invariants, inherited from the operation plane:
--   1. Authorization is not application. This row records the invocation's
--      lifecycle and its link to the authorized effect / child operation; the
--      real authority decision still runs through the ordinary action pipeline
--      (grant, gateway, requirements) against the REAL action name.
--   2. (operation_id, provider_tool_call_id) is the at-most-once key. A redelivered
--      tool call returns the recorded row; the same id with a different payload is
--      an integrity failure, never a second action.

-- ── operations: parent/origin linkage ────────────────────────────────────────
-- A child operation an invocation places (browser.run started from inside a live
-- call) points back at the operation that spawned it and the invocation that
-- caused it. The child's terminal wake routes to the parent operation (not the
-- top-level task) so the parent driver can fold the result into the live session;
-- origin_invocation_id lets that fold find the exact invocation to complete. Both
-- are backend-owned: the model never authors them.
alter table operations
  add column parent_operation_id  text references operations (id),
  add column origin_invocation_id text;
-- A parent's open children, for the child-settled fold and the cancel cascade.
create index operations_parent_idx on operations (parent_operation_id)
  where parent_operation_id is not null;

-- ── operation_invocations ────────────────────────────────────────────────────
-- One row per action a live operation invokes. status is the invocation's own
-- lifecycle; wait_phase names what a waiting invocation waits on (a user input, a
-- human approval of a paused effect, or a child operation). continuation decides
-- what happens when the driving session ends before the invocation resolves:
-- 'live_only' work (a lookup whose only purpose is to continue the conversation,
-- or a request for user input) is canceled, while 'post_call_ok' work (a started
-- browser run, a sent email) is allowed to finish. params holds redacted
-- arguments; raw secrets never rest here. params_digest binds the tool-call id to
-- its exact payload so a replay with a different payload is caught. effect_index
-- links the operation_effect the invocation authorized; child_operation_id links
-- the operation it placed; need_id links the need it is paused on.
create table operation_invocations (
  id                    text        primary key check (id ~ '^inv_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  operation_id          text        not null references operations (id),
  org_id                text        not null references organizations (id),
  mode                  text        not null check (mode in ('live', 'test')),
  provider_tool_call_id text        not null,
  action_name           text        not null,
  params                jsonb       not null default '{}',
  params_digest         text        not null,
  continuation          text        not null default 'live_only' check (continuation in
                          ('live_only', 'post_call_ok')),
  status                text        not null default 'queued' check (status in
                          ('queued', 'running', 'waiting', 'completed', 'failed',
                           'denied', 'canceled', 'indeterminate')),
  wait_phase            text        not null default '' check (wait_phase in
                          ('', 'input', 'approval', 'child')),
  effect_index          int,
  child_operation_id    text        references operations (id),
  -- need_id is a soft link, not a foreign key, matching operation_effects.need_id:
  -- it records which need gates this invocation without constraining write order.
  need_id               text,
  result                jsonb,
  result_labels         jsonb,
  error_code            text        not null default '',
  -- Durable work-queue bookkeeping: attempts and the retry clock, plus the lease
  -- the running worker holds. next_attempt_at is null for a fresh item (claim it
  -- now) and a backoff time after a failed attempt.
  attempts              int         not null default 0,
  lease_token           text        not null default '',
  lease_expires_at      timestamptz,
  next_attempt_at       timestamptz,
  created_at            timestamptz not null default now(),
  started_at            timestamptz,
  finished_at           timestamptz
);
-- The dedupe / integrity key: one invocation per (operation, provider tool call).
create unique index operation_invocations_tool_idx
  on operation_invocations (operation_id, provider_tool_call_id);
-- The runner's claim sweep: fresh and lease-expired work, oldest attempt first.
create index operation_invocations_claim_idx
  on operation_invocations (status, lease_expires_at)
  where status in ('queued', 'running');
-- An operation's still-open invocations, for the per-op in-flight cap and for the
-- decision, when a call ends, of what to cancel and what to let finish.
create index operation_invocations_open_idx on operation_invocations (operation_id)
  where status in ('queued', 'running', 'waiting');
