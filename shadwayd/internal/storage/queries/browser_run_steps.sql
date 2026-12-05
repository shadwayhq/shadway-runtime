-- browser_run_steps is the per-computer-action claim log: one row per proposed
-- act, inserted BEFORE dispatch under the run's row lock, so an interrupted
-- worker's successor sees exactly what may have been sent and reconciles by
-- observation instead of re-dispatching.

-- InsertBrowserRunStep records a claimed step. The store derives step_index
-- from the run's steps_taken under the run row lock, so the primary key can
-- never collide and claiming is what consumes the step budget.
-- name: InsertBrowserRunStep :one
insert into browser_run_steps (
  run_operation_id, step_index, action_kind, action_params,
  model_rationale, url_before, authority_version
)
values ($1, $2, $3, $4, $5, $6, $7)
returning *;

-- SettleBrowserRunStep writes a step's outcome: executed, indeterminate, or
-- resolved with its reconciliation verdict. resolved_at is stamped only when
-- the step reaches a resting state.
-- name: SettleBrowserRunStep :one
update browser_run_steps set
  status = $3,
  resolution = $4,
  url_after = $5,
  error = $6,
  resolved_at = case when $3 in ('resolved', 'indeterminate') then now() else resolved_at end
where run_operation_id = $1 and step_index = $2
returning *;

-- GetLastUnresolvedBrowserRunStep returns the run's newest step still awaiting
-- an outcome — what a takeover reconciles before driving further.
-- name: GetLastUnresolvedBrowserRunStep :one
select * from browser_run_steps
where run_operation_id = $1
  and status in ('claimed', 'executed', 'indeterminate')
order by step_index desc
limit 1;

-- name: ListBrowserRunSteps :many
select * from browser_run_steps
where run_operation_id = $1
order by step_index;
