-- Threads: a person's chat with Shadway. Every read and lock is scoped to the
-- owning actor inside an org and mode, so one person never sees another's
-- threads, including a teammate's in the same workspace.

-- InsertThread creates a thread keyed by its first message's client id. A retry
-- with the same client id inserts nothing and the caller locks the original.
-- name: InsertThread :exec
insert into threads (id, org_id, mode, owner_actor_id, client_id, title, state)
values ($1, $2, $3, $4, $5, $6, $7)
on conflict (org_id, mode, owner_actor_id, client_id) do nothing;

-- name: LockThreadByClient :one
select * from threads
where org_id = $1 and mode = $2 and owner_actor_id = $3 and client_id = $4
for update;

-- name: LockThread :one
select * from threads
where id = $1 and org_id = $2 and mode = $3 and owner_actor_id = $4
for update;

-- name: GetThread :one
select * from threads
where id = $1 and org_id = $2 and mode = $3 and owner_actor_id = $4;

-- LockThreadByID locks a thread for background work that already knows the
-- thread's scope from an earlier scoped read (the narrator).
-- name: LockThreadByID :one
select * from threads where id = $1 for update;

-- ListThreads is the recents list, most recently updated first. The cursor is
-- the (updated_at, id) of the previous page's last row.
-- name: ListThreads :many
select id, title, state, mandate_id, created_at, updated_at from threads
where org_id = sqlc.arg('org_id') and mode = sqlc.arg('mode') and owner_actor_id = sqlc.arg('owner_actor_id')
  and (sqlc.narg('after_updated')::timestamptz is null
       or (updated_at, id) < (sqlc.narg('after_updated')::timestamptz, sqlc.narg('after_id')::text))
order by updated_at desc, id desc
limit sqlc.arg('page_limit');

-- UpdateThread writes every mutable column of a locked thread at once. Callers
-- read the row under lock, change it in memory, and write it back.
-- name: UpdateThread :exec
update threads set
  title = $2, state = $3, revision = $4, version = $5,
  draft = $6, summary = $7,
  mandate_id = $8, mandate_ids = $9, launch = $10,
  turn_id = $11, turn_client_id = $12, turn_started_at = $13, turn_owner = $14, turn_error = $15,
  watch_mandate_id = $16, narrated_seq = $17, narrations = $18, narration_claimed_until = $19,
  updated_at = $20, job_digest = $21
where id = $1;

-- ThreadVersion is the one read a thread stream polls, so a change another
-- instance wrote reaches it without a full reload every second.
-- name: ThreadVersion :one
select version from threads where id = $1;

-- name: ListThreadMessages :many
select * from thread_messages where thread_id = $1 order by seq;

-- name: GetThreadMessage :one
select * from thread_messages where thread_id = $1 and id = $2;

-- GetThreadReply finds the reply to a person's message, which is how a resent
-- message learns it was already answered.
-- name: GetThreadReply :one
select * from thread_messages
where thread_id = $1 and reply_to = $2 and role = 'assistant'
order by seq
limit 1;

-- name: LastThreadMessageSeq :one
select coalesce(max(seq), 0)::integer as seq from thread_messages where thread_id = $1;

-- name: InsertThreadMessage :exec
insert into thread_messages (thread_id, seq, id, role, kind, body, reply_to, created_at)
values ($1, $2, $3, $4, $5, $6, $7, $8);

-- InterruptThreadTurns fails every reply a stopping process still owns, so a
-- person who comes back sees a retryable failure rather than a reply that
-- never ends.
-- name: InterruptThreadTurns :execrows
update threads set turn_error = sqlc.arg('turn_error'), turn_owner = null, version = version + 1, updated_at = now()
where turn_owner = sqlc.arg('turn_owner') and turn_id is not null and turn_error is null;

-- DueThreadNarrations lists threads whose watched mandate has events past what
-- was narrated. A thread with a reply in progress or a live narration claim is
-- left for a later pass. The counter row holds the next sequence to allocate,
-- so the last allocated one is next_seq - 1.
-- name: DueThreadNarrations :many
select t.id, t.org_id, t.mode, t.owner_actor_id, t.watch_mandate_id::text as mandate_id, t.narrated_seq,
       (s.next_seq - 1)::bigint as head
from threads t
join mandate_event_seq s on s.mandate_id = t.watch_mandate_id
where t.watch_mandate_id is not null
  and s.next_seq - 1 > t.narrated_seq
  and (t.turn_id is null or t.turn_error is not null)
  and (t.narration_claimed_until is null or t.narration_claimed_until < now())
order by t.updated_at
limit sqlc.arg('page_limit');

-- ClaimThreadNarration leases a thread's narration to one process for a short
-- window. It commits on its own, so no connection or lock is held while the
-- model writes the narration; the finish is guarded on narrated_seq instead.
-- name: ClaimThreadNarration :execrows
update threads set narration_claimed_until = now() + make_interval(secs => sqlc.arg('lease_seconds')::integer)
where id = sqlc.arg('id') and narrated_seq = sqlc.arg('narrated_seq')
  and watch_mandate_id is not null
  and (turn_id is null or turn_error is not null)
  and (narration_claimed_until is null or narration_claimed_until < now());
