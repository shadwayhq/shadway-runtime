-- EnqueueIngressEvent holds one verified delivery for routing. A copy of a
-- delivery already waiting is absorbed.
-- name: EnqueueIngressEvent :exec
insert into ingress_inbox (provider, provider_event_id, event)
values ($1, $2, $3)
on conflict (provider, provider_event_id) do nothing;

-- LeaseIngressEvents claims up to batch_limit due, unleased deliveries for one
-- drain pass, oldest first.
-- name: LeaseIngressEvents :many
update ingress_inbox set
  lease_token = sqlc.arg(lease_token),
  lease_expires_at = sqlc.arg(lease_until)
where id in (
  select i.id from ingress_inbox i
  where i.next_attempt_at <= sqlc.arg(now)
    and (i.lease_expires_at is null or i.lease_expires_at < sqlc.arg(now))
  order by i.id
  limit sqlc.arg(batch_limit)
  for update skip locked
)
returning id, provider, provider_event_id, event, attempts;

-- DeleteIngressEvent removes a routed delivery, only while the caller still
-- holds its lease.
-- name: DeleteIngressEvent :exec
delete from ingress_inbox where id = $1 and lease_token = $2;

-- RetryIngressEvent records a failed route and releases the lease until
-- next_attempt_at.
-- name: RetryIngressEvent :exec
update ingress_inbox set
  attempts = attempts + 1, next_attempt_at = sqlc.arg(next_attempt_at), last_error = sqlc.arg(last_error),
  lease_token = null, lease_expires_at = null
where id = sqlc.arg(id) and lease_token = sqlc.arg(lease_token);

-- PostponeIngressEvent releases the lease until next_attempt_at without
-- counting a failure (a tenant over its rate).
-- name: PostponeIngressEvent :exec
update ingress_inbox set
  next_attempt_at = sqlc.arg(next_attempt_at), lease_token = null, lease_expires_at = null
where id = sqlc.arg(id) and lease_token = sqlc.arg(lease_token);

-- ReleaseHeldIngressEvent hands a leased delivery back exactly as it was.
-- name: ReleaseHeldIngressEvent :exec
update ingress_inbox set lease_token = null, lease_expires_at = null
where id = $1 and lease_token = $2;
