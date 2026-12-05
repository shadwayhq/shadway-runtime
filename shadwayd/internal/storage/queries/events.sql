-- The public events read model plus the outbox write path. Events are written in
-- the same transaction as the state change they describe, so an event is never
-- emitted without its state and state never changes without its event. The
-- workspace listing is in reverse occurrence order, optionally narrowed to a set
-- of types and/or one mandate.

-- AllocateEventSequence hands out the next per-mandate sequence number under a row
-- lock. The first call for a mandate creates the counter at 2 and returns 1;
-- every later call bumps the counter and returns the value it just consumed. The
-- upsert takes the lock, so concurrent producers for the same mandate serialize
-- here and never collide on a number, while producers for different mandates
-- (different rows) never block each other.
-- name: AllocateEventSequence :one
insert into mandate_event_seq (mandate_id, next_seq)
values ($1, 2)
on conflict (mandate_id) do update set next_seq = mandate_event_seq.next_seq + 1
returning (next_seq - 1)::bigint as sequence;

-- EventExistsByDedupe reports whether this source change was already appended. The
-- outbox checks it before taking a sequence number, so a normal retry appends
-- nothing and wastes no number. Two producers racing can both pass this check; the
-- loser wastes its number at InsertEvent, leaving a gap. That is fine: sequence
-- numbers always increase but can have gaps.
-- name: EventExistsByDedupe :one
select exists (
  select 1 from events where mandate_id = $1 and dedupe_key = $2
);

-- InsertEvent appends one public event. ON CONFLICT DO NOTHING on the dedupe key
-- is the last guard against a producer race the pre-check misses: the event is
-- inserted once, and the losing racer appends nothing. That racer already took a
-- sequence number, so the number is wasted and the sequence has a gap. Consumers
-- expect that.
-- name: InsertEvent :one
insert into events (id, org_id, mode, mandate_id, sequence, type, data, occurred_at, dedupe_key)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
on conflict (mandate_id, dedupe_key) do nothing
returning id;

-- EnqueueWebhookDeliveries fans a newly inserted event out to the active
-- endpoints subscribed to its exact type or wildcard. The deterministic id and
-- unique pair make a racing/idempotent append harmless.
-- name: EnqueueWebhookDeliveries :exec
insert into webhook_deliveries (id, org_id, mode, endpoint_id, event_id, next_attempt_at)
select 'whd_' || upper(substr(md5(w.id || ':' || sqlc.arg('event_id')::text), 1, 26)),
       w.org_id, w.mode, w.id, sqlc.arg('event_id')::text, now()
from webhook_endpoints w
where w.org_id = sqlc.arg('org_id')::text
  and w.mode = sqlc.arg('mode')::text
  and w.status = 'enabled'
  and (sqlc.arg('event_type')::text = any(w.subscribed_events) or '*' = any(w.subscribed_events))
on conflict (endpoint_id, event_id) do nothing;

-- name: GetEvent :one
select * from events where id = $1 and org_id = $2 and mode = $3;

-- ListEvents returns a workspace page newest first. The cursor is the
-- (occurred_at, id) of the previous page's last row. The two filters are
-- independent: a null types array or a null mandate means "no filter on that
-- dimension", so any combination composes.
-- name: ListEvents :many
select * from events
where org_id = $1 and mode = $2
  and (sqlc.narg('types')::text[] is null or type = any(sqlc.narg('types')::text[]))
  and (sqlc.narg('mandate')::text is null or mandate_id = sqlc.narg('mandate')::text)
  and (
    sqlc.narg('after_occurred')::timestamptz is null
    or (occurred_at, id) < (sqlc.narg('after_occurred')::timestamptz, sqlc.narg('after_id')::text)
  )
order by occurred_at desc, id desc
limit $3;

-- ListEventsAsc returns workspace events oldest first, resuming strictly after the
-- (occurred_at, id) cursor. This is the workspace stream's follow query. A
-- workspace has no single event sequence across its mandates, so it resumes by
-- (occurred_at, id), the same cursor the REST list uses.
-- name: ListEventsAsc :many
select * from events
where org_id = $1 and mode = $2
  and (
    sqlc.narg('after_occurred')::timestamptz is null
    or (occurred_at, id) > (sqlc.narg('after_occurred')::timestamptz, sqlc.narg('after_id')::text)
  )
order by occurred_at asc, id asc
limit $3;

-- ListMandateEventsAsc returns one mandate's events oldest first, resuming
-- strictly after after_seq (0 means from the start). It backs the mandate REST
-- list and the SSE stream. Per-mandate sequence numbers always increase but can
-- have gaps (see AllocateEventSequence). Resume works by asking for numbers
-- greater than the last one seen, so the strict > below skips any gap.
-- name: ListMandateEventsAsc :many
select * from events
where org_id = $1 and mode = $2 and mandate_id = $3 and sequence > $4
order by sequence asc
limit $5;
