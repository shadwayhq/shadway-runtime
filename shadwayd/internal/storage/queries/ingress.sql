-- The inbound-webhook pipeline's durable state: the exactly-once claim over
-- ingress_dedupe, the normalized event record, and the correlations a task wrote
-- when it began an outbound interaction. The router (in the SDK ingress package)
-- drives these through the storage adapters; database time and atomic writes make
-- an at-least-once provider delivery process exactly once.

-- ClaimIngressEvent acquires an event's processing lease. A new, released, or
-- expired lease is (re)claimed with a fresh token and a bounded expiry; a live
-- lease held by someone else, or an already-completed event, updates nothing —
-- the caller distinguishes the three by inspecting the returned row (a NULL
-- lease_token that is not completed means the claim did not land). The whole
-- decision is one statement so competing deliveries cannot both acquire.
-- name: ClaimIngressEvent :one
insert into ingress_dedupe (provider, provider_event_id, lease_token, lease_expires_at)
values ($1, $2, sqlc.arg('token')::text, sqlc.arg('lease_expires')::timestamptz)
on conflict (provider, provider_event_id) do update set
  lease_token = sqlc.arg('token')::text,
  lease_expires_at = sqlc.arg('lease_expires')::timestamptz
where ingress_dedupe.completed_at is null
  and (ingress_dedupe.lease_token is null
    or ingress_dedupe.lease_expires_at < now())
returning provider, provider_event_id, lease_token, lease_expires_at, completed_at;

-- GetIngressEvent reads the current dedupe row, so a claim that updated nothing
-- (ON CONFLICT ... WHERE not satisfied) can be classified: completed_at set means
-- the event is done (duplicate); a live lease owned by another delivery means
-- busy.
-- name: GetIngressEvent :one
select provider, provider_event_id, lease_token, lease_expires_at, completed_at
from ingress_dedupe where provider = $1 and provider_event_id = $2;

-- CompleteIngressEvent marks the event processed, but only while the caller's
-- token still owns the lease; a stale token matches no row and mutates nothing,
-- so a resurrected slow worker cannot complete an event another delivery has
-- taken over.
-- name: CompleteIngressEvent :exec
update ingress_dedupe set completed_at = now(), lease_token = null
where provider = $1 and provider_event_id = $2 and lease_token = $3;

-- ReleaseIngressEvent drops the caller's lease on a failure so a retry can
-- reclaim immediately instead of waiting out the expiry. Token-guarded like
-- Complete.
-- name: ReleaseIngressEvent :exec
update ingress_dedupe set lease_token = null, lease_expires_at = null
where provider = $1 and provider_event_id = $2 and lease_token = $3;

-- RecordExternalEvent persists one normalized occurrence, idempotent on
-- (provider, provider_event_id): a retried route after a lost acknowledgement
-- inserts nothing and preserves the first payload. org_id and mode are NULL for a
-- true orphan (no tenant could be resolved), filled from the matched correlation
-- otherwise.
-- name: RecordExternalEvent :exec
insert into external_events (
  id, org_id, mode, provider, provider_event_id, capability, kind,
  task_id, correlation_key, payload, proof, received_at
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
on conflict (provider, provider_event_id) do nothing;

-- LookupCorrelation resolves one capability's correlation key to the task that
-- owns it, within a tenant scope. The router calls it once per candidate key in
-- decreasing specificity; the first hit wins.
-- name: LookupCorrelation :one
select task_id from capability_correlations
where org_id = $1 and mode = $2 and capability = $3 and correlation_key = $4;

-- PutCorrelation records the link from a correlation key to a task when the task
-- begins an outbound interaction. Insert-once: re-writing the same key is a no-op,
-- so a replayed send does not disturb an existing correlation.
-- name: PutCorrelation :exec
insert into capability_correlations (org_id, mode, capability, correlation_key, task_id)
values ($1, $2, $3, $4, $5)
on conflict (org_id, mode, capability, correlation_key) do nothing;
