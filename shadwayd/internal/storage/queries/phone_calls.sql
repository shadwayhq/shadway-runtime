-- phone_calls is the phone provider's call record: one row per outbound attempt,
-- keyed by the loop's operation id (also written into Retell metadata so an
-- ambiguous create can be adopted from a webhook that echoes it). Inbound calls
-- land here too, on call_started, keyed "inbound:<call_id>". Backs the provider's
-- strict no-redial claim, the outbound ownership check on get_call, and the
-- ingress correlator's resolution of a Retell id back to its task.

-- ClaimPhoneCall inserts the call record when its operation id is absent and
-- returns the surviving row either way, plus whether this call inserted it. The
-- caller whose insert took the row owns the single POST; a replay gets the
-- original record back and dispatches nothing.
-- name: ClaimPhoneCall :one
insert into phone_calls (
  operation_id, org_id, mode, task_id, agent_id, phone_number_id,
  ref, action, direction, from_number, to_number, request_hash, sensitive
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
on conflict (operation_id) do update set operation_id = phone_calls.operation_id
returning *, (xmax = 0) as inserted;

-- SetPhoneCallRootOperation links a phone call to the operation row that owns its
-- lifecycle, so the ingress tap and the parent's snapshot follow it. Run in the
-- same transaction as the dual-write claim.
-- name: SetPhoneCallRootOperation :exec
update phone_calls set
  root_operation_id = sqlc.arg(root_operation_id),
  mandate_id = coalesce(mandate_id, sqlc.narg(mandate_id)),
  updated_at = now()
where operation_id = sqlc.arg(operation_id);

-- name: GetPhoneCall :one
select * from phone_calls where operation_id = $1;

-- name: GetPhoneCallForUpdate :one
select * from phone_calls where operation_id = $1 for update;

-- GetPhoneCallByProviderID resolves a Retell call id to its record — the outbound
-- event correlator and the get_call ownership check both read it. The partial
-- unique index makes at most one row match.
-- name: GetPhoneCallByProviderID :one
select * from phone_calls where provider_call_id = $1 and provider_call_id <> '';

-- UpdatePhoneCall writes the mutable outcome. The store computes the fields under a
-- row lock so a monotonic status never regresses and provider_call_id is adopted
-- exactly once; the historical snapshots and canonical request are never rewritten.
-- name: UpdatePhoneCall :one
update phone_calls set
  status = $2,
  error_code = $3,
  provider_call_id = $4,
  updated_at = now()
where operation_id = $1
returning *;
