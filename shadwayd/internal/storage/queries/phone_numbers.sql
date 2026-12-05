-- phone_numbers is the org-level number pool, the per-agent assignment, and the
-- public projection (the pn_ id is the public resource id). The backing
-- managed_resources row stays authoritative for the provisioning lifecycle; this
-- table owns only the assignment state machine. Nothing here is sensitive — the
-- supplier number id and SIP credentials live sealed on the managed_resources row.

-- name: CreatePhoneNumber :one
insert into phone_numbers (id, org_id, mode, resource_id, e164, assignment_status)
values ($1, $2, $3, $4, $5, $6)
returning *;

-- name: GetPhoneNumber :one
select * from phone_numbers where id = $1 and org_id = $2 and mode = $3;

-- name: GetPhoneNumberByResource :one
select * from phone_numbers where resource_id = $1;

-- GetPhoneNumberByE164 resolves an inbound call's receiving number to its pool
-- row, so the inbound decision hook can scope it to a tenant before trusting any
-- forgeable field. The partial unique index makes at most one row match.
-- name: GetPhoneNumberByE164 :one
select * from phone_numbers where e164 = $1 and e164 <> '';

-- GetPhoneNumberByAgent resolves an agent to the number bound to it — the runtime
-- resolution behind a task's resource pin and the inbound routing decision. Only a
-- settled binding counts, so draining/unassigning numbers still route existing
-- work but are not offered to new mandates.
-- name: GetPhoneNumberByAgent :one
select * from phone_numbers
where assigned_agent_id = $1 and org_id = $2 and mode = $3
  and assignment_status in ('assigned', 'draining');

-- ListPhoneNumbers returns up to limit rows for a tenant scope, newest first,
-- resuming strictly after the (afterCreated, afterID) cursor. An empty statuses
-- filter means no status filter.
-- name: ListPhoneNumbers :many
select * from phone_numbers
where org_id = $1 and mode = $2
  and (cardinality(@statuses::text[]) = 0 or assignment_status = any(@statuses::text[]))
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $3;

-- CountActivePhoneNumbers counts every number a tenant holds that is not yet
-- released — the quota denominator, read FOR UPDATE inside the reservation tx so a
-- concurrent create cannot slip a second row past max_phone_numbers.
-- name: CountActivePhoneNumbers :one
select count(*) from phone_numbers
where org_id = $1 and mode = $2 and assignment_status <> 'released';

-- ClaimAvailablePhoneNumber atomically takes the oldest available number and moves
-- it into 'assigning' toward desired_agent_id. SKIP LOCKED keeps two concurrent
-- claims from taking the same row; ErrNoRows means the pool is empty and the
-- caller must provision.
-- name: ClaimAvailablePhoneNumber :one
update phone_numbers set
  assignment_status = 'assigning',
  desired_agent_id = @desired_agent_id,
  updated_at = now()
where id = (
  select p.id from phone_numbers p
  where p.org_id = @org_id and p.mode = @mode and p.assignment_status = 'available'
  order by p.created_at asc
  for update skip locked
  limit 1
)
returning *;

-- TransitionPhoneNumber advances one row's assignment state under a from-guard: the
-- update lands only when the row is still in from_status, so a stale convergence
-- pass loses to the state the row is actually in. The caller supplies the complete
-- desired assignment fields for the new state.
-- name: TransitionPhoneNumber :one
update phone_numbers set
  assignment_status = @to_status,
  assigned_agent_id = sqlc.narg('assigned_agent_id'),
  desired_agent_id = sqlc.narg('desired_agent_id'),
  quarantined_until = sqlc.narg('quarantined_until'),
  e164 = case when @e164::text <> '' then @e164 else e164 end,
  last_error = @last_error,
  updated_at = now()
where id = @id and org_id = @org_id and mode = @mode and assignment_status = @from_status
returning *;

-- ListDrainingPhoneNumbers returns numbers whose agent dropped the capability and
-- which are waiting for their last task pin to clear. The converger checks each
-- against active task pins before unbinding.
-- name: ListDrainingPhoneNumbers :many
select * from phone_numbers
where assignment_status = 'draining'
order by updated_at asc
limit $1;

-- ListExpiredQuarantinePhoneNumbers returns quarantined numbers whose cooldown has
-- elapsed, so the sweep can return them to the pool.
-- name: ListExpiredQuarantinePhoneNumbers :many
select * from phone_numbers
where assignment_status = 'quarantined'
  and quarantined_until is not null
  and quarantined_until <= @now::timestamptz
order by quarantined_until asc
limit $1;

-- CountActiveTaskPinsForResource counts task pins still held on a resource by
-- mandates that have not finished — the guard that keeps a number from being
-- unbound or released while a running task still relies on it.
-- name: CountActiveTaskPinsForResource :one
select count(*) from task_resource_pins p
join tasks t on t.task_id = p.task_id
join mandates m on m.id = t.mandate_id
where p.resource_id = $1
  and m.status not in ('completed', 'canceled', 'failed', 'expired');

-- UpdatePhoneNumberProfile writes what a person sets on a number: the name it
-- shows as, what happens when someone calls, and where it rings.
-- name: UpdatePhoneNumberProfile :one
update phone_numbers set
  display_name = sqlc.arg(display_name),
  display_name_status = sqlc.arg(display_name_status),
  inbound_mode = sqlc.arg(inbound_mode),
  greeting = sqlc.arg(greeting),
  number_type = sqlc.arg(number_type),
  locality = sqlc.arg(locality),
  region = sqlc.arg(region),
  updated_at = now()
where id = sqlc.arg(id) and org_id = sqlc.arg(org_id) and mode = sqlc.arg(mode)
returning *;

-- ClearDefaultPhoneNumber unsets the workspace's default before another
-- number takes it, so the partial unique index never sees two.
-- name: ClearDefaultPhoneNumber :exec
update phone_numbers set is_default = false, updated_at = now()
where org_id = $1 and mode = $2 and is_default;

-- name: SetDefaultPhoneNumber :one
update phone_numbers set is_default = true, updated_at = now()
where id = $1 and org_id = $2 and mode = $3 and assignment_status <> 'released'
returning *;

-- name: GetDefaultPhoneNumber :one
select * from phone_numbers where org_id = $1 and mode = $2 and is_default;
