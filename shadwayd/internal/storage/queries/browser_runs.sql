-- browser_runs is the browser provider's run record: one row per browser.run
-- effect, keyed by the loop's operation id. Backs the provider's at-most-once
-- run claim, the runner's fenced lease ownership, the signal correlator's
-- resolution of a run back to its task, and the public run projection.

-- ClaimBrowserRun inserts the run record when its operation id is absent and
-- returns the surviving row either way, plus whether this call inserted it. The
-- caller whose insert took the row placed the run; a replay gets the original
-- record back and creates nothing.
-- name: ClaimBrowserRun :one
insert into browser_runs (
  operation_id, id, org_id, mode, task_id, agent_id,
  objective, start_url, protected_aliases, prohibitions, max_spend_minor,
  max_steps, max_minutes, allowed_domains, viewport_width, viewport_height,
  model, request_hash
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
on conflict (operation_id) do update set operation_id = browser_runs.operation_id
returning *, (xmax = 0) as inserted;

-- name: GetBrowserRun :one
select * from browser_runs where operation_id = $1;

-- SetBrowserRunRootOperation links a browser run to the operation row that owns
-- its lifecycle, so the operation runner drives it and the legacy sweep skips it.
-- Run in the same transaction as the dual-write claim.
-- name: SetBrowserRunRootOperation :exec
update browser_runs set root_operation_id = $2, updated_at = now()
where operation_id = $1;

-- MirrorBrowserRunSession projects the operation-driven run's session state onto
-- the browser_runs row that backs the public /v1/browser-runs view. It is
-- unfenced because the operation lease already guarantees a single writer.
-- A replacement vendor session starts a new measured interval; its start must
-- replace the old start or a takeover will count the time spent waiting. It
-- also advances session_count, which tells a viewer its stream was replaced.
-- name: MirrorBrowserRunSession :exec
update browser_runs set
  status = $2,
  current_url = $3,
  result_summary = $4,
  provider_session_id = case when sqlc.arg(provider_session_id)::text = '' then provider_session_id else sqlc.arg(provider_session_id)::text end,
  session_replay_ref = case when sqlc.arg(session_replay_ref)::text = '' then session_replay_ref else sqlc.arg(session_replay_ref)::text end,
  steps_taken = sqlc.arg(steps_taken)::int,
  page_title = case when sqlc.arg(page_title)::text = '' then page_title else sqlc.arg(page_title)::text end,
  masked = masked or sqlc.arg(masked)::bool,
  session_count = session_count + case
    when sqlc.arg(provider_session_id)::text <> ''
      and sqlc.arg(provider_session_id)::text <> browser_runs.provider_session_id
      then 1 else 0 end,
  started_at = case
    when sqlc.arg(provider_session_id)::text <> ''
      and sqlc.arg(provider_session_id)::text <> browser_runs.provider_session_id
      then coalesce(sqlc.narg(started_at), browser_runs.started_at)
    else coalesce(browser_runs.started_at, sqlc.narg(started_at)) end,
  finished_at = case
    when sqlc.arg(provider_session_id)::text <> ''
      and sqlc.arg(provider_session_id)::text <> browser_runs.provider_session_id
      then null
    else coalesce(browser_runs.finished_at, sqlc.narg(finished_at)) end,
  session_seconds = case when sqlc.arg(session_seconds)::int > 0 then sqlc.arg(session_seconds)::int else session_seconds end,
  error_code = case when sqlc.arg(error_code)::text = '' then error_code else sqlc.arg(error_code)::text end,
  updated_at = now()
where operation_id = $1;

-- name: GetBrowserRunForUpdate :one
select * from browser_runs where operation_id = $1 for update;

-- GetBrowserRunByID resolves the public brn_ handle — the get_run/cancel_run
-- ownership checks, the signal correlator, and the public API all read it.
-- name: GetBrowserRunByID :one
select * from browser_runs where id = $1;

-- ListBrowserRunsByTask lists a task's runs, newest first, for the public
-- projection.
-- name: ListBrowserRunsByTask :many
select * from browser_runs
where org_id = $1 and mode = $2 and task_id = $3
order by created_at desc, id desc;

-- ListBrowserRunsByMandate lists the runs a mandate's tasks placed, newest
-- first, so a person watching the mandate can find a run while it is live
-- rather than only from the signal that reports it finished.
-- name: ListBrowserRunsByMandate :many
select b.* from browser_runs b
  join tasks t on t.task_id = b.task_id
where b.org_id = $1 and b.mode = $2 and t.mandate_id = $3
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (b.created_at, b.id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by b.created_at desc, b.id desc
limit sqlc.arg(row_limit);

-- LeaseBrowserRuns claims a batch of runs for one runner pass: fresh queued
-- work (bounded by the per-org in-flight cap), in-flight runs whose holder's
-- lease expired, and settled runs whose task-wake signal was never emitted.
-- The new lease token is the fence every subsequent mutation must present.
-- skip locked keeps concurrent sweeps from double-claiming a row mid-scan.
-- name: LeaseBrowserRuns :many
update browser_runs set
  lease_token = sqlc.arg(lease_token),
  lease_expires_at = sqlc.arg(lease_until),
  updated_at = now()
where operation_id in (
  select b.operation_id from browser_runs b
  where
    -- A run linked to an operation row is driven by the operation runner, not
    -- this legacy sweep. Filtering it out keeps exactly one runner per run while
    -- both coexist during the dual-write rollout.
    b.root_operation_id is null and (
    (b.status = 'queued'
      and (b.lease_expires_at is null or b.lease_expires_at < sqlc.arg(now))
      and (sqlc.arg(org_cap)::int <= 0 or (
        select count(*) from browser_runs c
        where c.org_id = b.org_id and c.mode = b.mode
          and c.status in ('starting', 'running')) < sqlc.arg(org_cap)::int))
    or (b.status in ('starting', 'running') and b.lease_expires_at < sqlc.arg(now))
    or (b.status in ('waiting_input', 'completed', 'failed', 'canceled', 'indeterminate')
      and b.wake_emitted_at is null
      and (b.lease_expires_at is null or b.lease_expires_at < sqlc.arg(now))))
  order by b.created_at
  limit sqlc.arg(batch_limit)
  for update skip locked
)
returning *;

-- RenewBrowserRunLease extends a lease the caller still holds. Zero rows means
-- the fence is lost — the token no longer matches — and the holder must stop
-- mutating immediately. A matching token proves no takeover happened, so
-- renewing an expired-but-unclaimed lease is safe.
-- name: RenewBrowserRunLease :execrows
update browser_runs set
  lease_expires_at = $3,
  updated_at = now()
where operation_id = $1 and lease_token = $2;

-- UpdateBrowserRun writes the mutable outcome. The store computes the fields
-- under a row lock (monotonic status, fence check); the claim-time snapshots
-- are never rewritten.
-- name: UpdateBrowserRun :one
update browser_runs set
  status = $2,
  error_code = $3,
  current_url = $4,
  result_summary = $5,
  provider_session_id = $6,
  session_replay_ref = $7,
  session_seconds = $8,
  started_at = $9,
  finished_at = $10,
  updated_at = now()
where operation_id = $1
returning *;

-- RequestBrowserRunCancel stamps the cancel request exactly once; a terminal
-- run is left untouched and simply returned. Both the model tool and the
-- public cancel endpoint land here, so cancellation never depends on the
-- runner being alive.
-- name: RequestBrowserRunCancel :one
update browser_runs set
  cancel_requested_at = coalesce(cancel_requested_at, now()),
  updated_at = now()
where operation_id = $1
  and status in ('queued', 'starting', 'running')
returning *;

-- MarkBrowserRunWakeEmitted records that the run's terminal signal was routed;
-- the sweep stops re-claiming the row for emission.
-- name: MarkBrowserRunWakeEmitted :execrows
update browser_runs set
  wake_emitted_at = now(),
  updated_at = now()
where operation_id = $1 and lease_token = $2 and wake_emitted_at is null;

-- MarkBrowserRunSensitive stamps the run's durable sensitive state, fenced by
-- the holder's lease. Sticky: it is never cleared, so a takeover inherits it.
-- Zero rows means the fence is lost (the write is idempotent for the holder).
-- name: MarkBrowserRunSensitive :execrows
update browser_runs set
  sensitive = true,
  updated_at = now()
where operation_id = $1 and lease_token = $2;

-- MarkOperationBrowserRunSensitive stamps the sensitive state of a run driven
-- as a durable operation. The operation's lease fences that driver's writes,
-- not this row's lease, so this write is unfenced: setting the bit is sticky
-- and fail-safe (a stale holder can only make a run more guarded).
-- name: MarkOperationBrowserRunSensitive :execrows
update browser_runs set
  sensitive = true,
  updated_at = now()
where operation_id = $1;

-- UpdateBrowserRunStepsTaken advances the claim-derived step budget counter;
-- the store calls it in the same transaction that inserts the claimed step.
-- name: UpdateBrowserRunStepsTaken :exec
update browser_runs set
  steps_taken = $2,
  updated_at = now()
where operation_id = $1;
