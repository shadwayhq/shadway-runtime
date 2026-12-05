-- Managed resources are private backend state: the provider-side inboxes,
-- numbers, and capacity Shadway operates for a tenant.
-- Nothing here is reachable from the public API; the callers are the
-- provisioning service, the reconciler, and operator commands.

-- InsertManagedResource is the idempotent front door of provisioning. A replay
-- with the same (org, mode, idempotency_key) returns the ORIGINAL row untouched
-- — the no-op DO UPDATE exists only so RETURNING yields the surviving row — so
-- a retried request can never create a second provider-side resource.
-- name: InsertManagedResource :one
insert into managed_resources (id, org_id, mode, resource_type, provider, idempotency_key, attributes)
values ($1, $2, $3, $4, $5, $6, $7)
on conflict (org_id, mode, idempotency_key)
  do update set idempotency_key = managed_resources.idempotency_key
returning *;

-- name: GetManagedResource :one
select * from managed_resources where id = $1 and org_id = $2 and mode = $3;

-- GetEmailInboxByConnectionID resolves a Composio connection id — carried in a
-- mailbox event and written into attributes on activation — to the inbox resource
-- and its tenant. Ingress uses it to scope an inbound reply to the mailbox it
-- actually arrived in before trusting any forgeable Message-ID. Only active
-- inboxes route; a provisioning or released one must not claim a delivery.
-- name: GetEmailInboxByConnectionID :one
select * from managed_resources
where resource_type = 'email_inbox' and status = 'active'
  and attributes->>'connection_id' = sqlc.arg('connection_id')::text;

-- GetManagedResourceForUpdate locks the row for a state transition, so two
-- drivers (an operator command and the reconciler, say) serialize instead of
-- both calling the provider.
-- name: GetManagedResourceForUpdate :one
select * from managed_resources where id = $1 and org_id = $2 and mode = $3 for update;

-- ListManagedResources pages one tenant scope newest first. Empty filter arrays
-- mean no filter, matching the commitments listing convention.
-- name: ListManagedResources :many
select * from managed_resources
where org_id = $1 and mode = $2
  and (cardinality(sqlc.arg('resource_types')::text[]) = 0
    or resource_type = any(sqlc.arg('resource_types')::text[]))
  and (cardinality(sqlc.arg('statuses')::text[]) = 0
    or status = any(sqlc.arg('statuses')::text[]))
  and (sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text))
order by created_at desc, id desc
limit $3;

-- OwnedActiveResource returns the newest active resource of a type that the
-- actor connected themselves. connected_by holds the person's sign-in id, which
-- federated_users maps to their actor in this workspace.
-- name: OwnedActiveResource :one
select mr.* from managed_resources mr
join federated_users fu
  on fu.organization_id = mr.org_id and fu.actor_id = sqlc.arg('actor_id')::text
where mr.org_id = sqlc.arg('org_id') and mr.mode = sqlc.arg('mode')
  and mr.resource_type = sqlc.arg('resource_type') and mr.status = 'active'
  and mr.attributes->>'connected_by' = fu.external_user_id
order by mr.created_at desc, mr.id desc
limit 1;

-- UpdateManagedResourceState settles one operation: the new status plus every
-- field the operation produced, and a cleared lease so the row is no longer
-- claimed. Ciphertext columns are passed through whole (null clears them, which
-- is how release drops credentials).
-- name: UpdateManagedResourceState :one
update managed_resources set
  status = $4,
  external_ref_ciphertext = $5,
  credentials_ciphertext = $6,
  webhook_secret_ciphertext = $7,
  webhook_configured = $8,
  attributes = $9,
  last_error = $10,
  op_started_at = null,
  updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- MarkManagedResourceInFlight moves a settled row back into an in-flight status
-- (repair -> provisioning, release -> releasing) and stamps the lease, claiming
-- it for the calling driver in one statement.
-- name: MarkManagedResourceInFlight :one
update managed_resources set
  status = $4,
  last_error = '',
  op_started_at = now(),
  op_attempts = op_attempts + 1,
  updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- ClaimStalledManagedResources is the reconciler's queue: in-flight rows whose
-- lease is absent or older than the cutoff — their driver has plausibly died —
-- claimed under SKIP LOCKED so concurrent reconcilers never double-drive one
-- row, oldest first so nothing starves.
-- name: ClaimStalledManagedResources :many
update managed_resources set
  op_started_at = now(),
  op_attempts = op_attempts + 1,
  updated_at = now()
where id in (
  select id from managed_resources
  where status in ('provisioning', 'releasing')
    and (op_started_at is null or op_started_at < sqlc.arg('stale_before')::timestamptz)
  order by updated_at
  limit sqlc.arg('batch')::int
  for update skip locked
)
returning *;

-- RecordProviderCost writes one cost row, once per operation id, so a replayed
-- operation cannot double-count what the provider charged.
-- name: RecordProviderCost :exec
insert into provider_costs (operation_id, org_id, mode, resource_id, provider, kind, amount_micros, currency, occurred_at, source_operation_id, amount_decimal, cost_known, correction_of)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, sqlc.narg(amount_decimal)::text::numeric, $11, $12)
on conflict (operation_id) do nothing;

-- name: ListProviderCostsByResource :many
select * from provider_costs
where resource_id = $1 and org_id = $2 and mode = $3
order by occurred_at desc, operation_id desc;
