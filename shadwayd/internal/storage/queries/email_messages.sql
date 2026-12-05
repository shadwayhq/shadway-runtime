-- The Resend sending provider's store: one send record and its sealed body per
-- idempotency key. Backs the provider's two-phase send (claim before dispatch,
-- promote after), the get_delivery ownership check (by Resend id), and the
-- cross-provider reply bridge (by RFC Message-ID). Nothing here is public; the
-- caller is the provider running inside the durable execute step.

-- ClaimEmailMessage inserts the send record when its key is absent and returns
-- the surviving row either way — the one caller whose insert took the row is the
-- one whose returned row matches these bytes; a replay gets the original record
-- back and dispatches nothing new.
-- name: ClaimEmailMessage :one
insert into email_messages (
  idempotency_key, org_id, mode, task_id, ref, action, status,
  from_address, from_name, recipients, cc, bcc, reply_to, subject,
  request_hash, body_ciphertext, body_html, attempted_at
)
values ($1, $2, $3, $4, $5, $6, 'attempting',
  $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
on conflict (idempotency_key) do update set idempotency_key = email_messages.idempotency_key
returning *, (xmax = 0) as inserted;

-- name: GetEmailMessage :one
select * from email_messages where idempotency_key = $1;

-- GetEmailMessageByProviderID resolves a Resend id to its send record — the
-- get_delivery ownership check and delivery-event correlation both read it. The
-- partial unique index makes at most one row match.
-- name: GetEmailMessageByProviderID :one
select * from email_messages where provider_message_id = $1 and provider_message_id <> '';

-- GetEmailMessageByRFCMessageID resolves a canonical RFC Message-ID to the send
-- it identifies — the reply bridge's lookup. Newest first so a re-used id (never
-- expected in practice) resolves deterministically.
-- name: GetEmailMessageByRFCMessageID :one
select * from email_messages
where rfc_message_id = $1 and rfc_message_id <> ''
order by attempted_at desc
limit 1;

-- PutEmailMessage upserts the mutable outcome fields on promotion or enrichment.
-- The canonical request columns and the sealed body are written once at claim and
-- never rewritten here, so a promotion cannot mutate what was sent.
-- name: PutEmailMessage :one
update email_messages set
  status = $2,
  error_code = $3,
  provider_message_id = $4,
  rfc_message_id = $5,
  updated_at = now()
where idempotency_key = $1
returning *;
