-- Failed browsing turns, saved page text, and held sessions.

-- name: RecordBrowserTurnFailure :exec
insert into browser_turn_failures (run_id, org_id, mode, reason, stop_reason, tool_calls, output_tokens, reasoning_tokens, model, provider)
values ($1, $2, $3, $4, $5, $6, sqlc.narg(output_tokens), sqlc.narg(reasoning_tokens), $7, $8);

-- name: InsertBrowserCapture :one
insert into browser_captures (id, run_id, org_id, mode, seq, label, url, text)
values ($1, $2, $3, $4,
  coalesce((select max(c.seq) from browser_captures c where c.run_id = $2), 0) + 1,
  $5, $6, $7)
returning *;

-- name: ListBrowserCaptures :many
select * from browser_captures where run_id = $1 order by seq limit 100;

-- HoldBrowserSession marks a finished run's session as open for the job's
-- next browser step until held_until.
-- name: HoldBrowserSession :exec
update browser_runs set held_until = $2, updated_at = now() where operation_id = $1;

-- TakeHeldBrowserSession hands the newest still-held session in a task, or
-- in an earlier job of the same chat thread, to a new run, once: the old row
-- lets go of its session id in the same statement, so the one-run-per-session
-- index holds and no other run can take it too. A follow-up question in a
-- chat starts a new job, and it is the step most likely to want the page the
-- last job left open.
-- name: TakeHeldBrowserSession :one
with picked as (
  select b.operation_id, b.provider_session_id, b.current_url, b.started_at
  from browser_runs b
  where b.operation_id <> sqlc.arg(taker)
    and b.held_until > sqlc.arg(now) and b.provider_session_id <> ''
    and (b.task_id = sqlc.arg(task_id) or exists (
      select 1 from mandates held, mandates taking
      where held.id = b.task_id and taking.id = sqlc.arg(task_id)
        and held.org_id = taking.org_id
        and coalesce(taking.metadata->>'thread_id', '') <> ''
        and held.metadata->>'thread_id' = taking.metadata->>'thread_id'))
  order by b.held_until desc
  limit 1
  for update skip locked
)
update browser_runs set held_until = null, provider_session_id = '', updated_at = now()
from picked
where browser_runs.operation_id = picked.operation_id
returning picked.operation_id, picked.provider_session_id, picked.current_url, picked.started_at;

-- ExpiredBrowserHolds claims held sessions whose hold has passed, so they
-- can be released.
-- name: ExpiredBrowserHolds :many
update browser_runs set held_until = null, updated_at = now()
where operation_id in (
  select b.operation_id from browser_runs b
  where b.held_until is not null and b.held_until <= sqlc.arg(now)
  limit sqlc.arg(row_limit)
  for update skip locked
)
returning operation_id, provider_session_id;

-- name: ListBrowserTurnFailures :many
select * from browser_turn_failures where run_id = $1 order by at limit 200;
