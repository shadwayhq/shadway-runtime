-- The mailbox sending provider's store: one send record per idempotency key,
-- backing the provider's two-phase send (claim before dispatch, promote after)
-- and the same-provider reply bridge (a thread correlation written on promotion).
-- Nothing here is public; the caller is the provider running inside the durable
-- execute step. Unlike email_messages there is no sealed body — the backend has
-- no idempotency key, so the channel recovers by searching sent mail, never by
-- reconstructing a payload.

-- ClaimMailboxMessage inserts the send record when its key is absent and returns
-- the surviving row either way — the one caller whose insert took the row owns
-- the dispatch; a replay or a losing race gets the original record back and
-- dispatches nothing new.
-- name: ClaimMailboxMessage :one
insert into mailbox_messages (
  idempotency_key, org_id, mode, task_id, ref, action, status,
  message_id, thread_id, recipients, subject, attempted_at
)
values ($1, $2, $3, $4, $5, $6, 'attempting',
  $7, $8, $9, $10, $11)
on conflict (idempotency_key) do update set idempotency_key = mailbox_messages.idempotency_key
returning *, (xmax = 0) as inserted;

-- name: GetMailboxMessage :one
select * from mailbox_messages where idempotency_key = $1;

-- PutMailboxMessage upserts the mutable outcome fields on promotion. The
-- recipients and subject captured at claim are never rewritten, so a promotion
-- cannot alter what was sent; thread_id and message_id are learned from the
-- receipt (a send's thread is only known after dispatch).
-- name: PutMailboxMessage :one
update mailbox_messages set
  status = $2,
  error_code = $3,
  message_id = $4,
  thread_id = $5,
  updated_at = now()
where idempotency_key = $1
returning *;
