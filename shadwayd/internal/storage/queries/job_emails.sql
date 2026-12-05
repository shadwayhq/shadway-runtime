-- Email inside the job (docs/EMAIL.md): the record people read of every email
-- a job sends or receives, the workspace's email settings, its do-not-email
-- list, and people's signatures.

-- InsertJobEmail writes an email once per idempotency key and returns the
-- surviving row, so a replayed send finds the email it already scheduled.
-- name: InsertJobEmail :one
insert into job_emails (
  id, org_id, mode, mandate_id, task_id, operation_id, batch_id, direction, action,
  idempotency_key, sender_kind, from_address, from_name, recipients, cc, subject,
  body_ciphertext, body_html, attachments, thread_id, message_id, provider_message_id,
  rfc_message_id, reply_to_email_id, status, send_at, sent_at
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
  $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27)
on conflict (idempotency_key) where idempotency_key <> ''
  do update set idempotency_key = job_emails.idempotency_key
returning *;

-- name: GetJobEmail :one
select * from job_emails where org_id = $1 and mode = $2 and id = $3;

-- name: GetJobEmailByID :one
select * from job_emails where id = $1;

-- name: GetJobEmailByKey :one
select * from job_emails where idempotency_key = $1;

-- name: GetJobEmailByProviderID :one
select * from job_emails where provider_message_id = $1;

-- ListMandateEmails pages a job's emails oldest first after a cursor.
-- name: ListMandateEmails :many
select * from job_emails
where org_id = $1 and mode = $2 and mandate_id = $3
  and (created_at, id) > (sqlc.arg(after_at)::timestamptz, sqlc.arg(after_id)::text)
order by created_at, id
limit $4;

-- name: ListBatchEmails :many
select * from job_emails
where org_id = $1 and mode = $2 and batch_id = $3
order by coalesce(send_at, created_at), id;

-- ListThreadEmails is one conversation in a job: the outbound emails on the
-- thread and the replies that arrived on it.
-- name: ListThreadEmails :many
select * from job_emails
where org_id = $1 and mode = $2 and mandate_id = $3 and thread_id = $4
order by coalesce(sent_at, send_at, created_at), id;

-- OpenBatchFor finds the batch a new email joins: the same job sending the
-- same subject within the window. Batch ids are the first email's id.
-- name: OpenBatchFor :one
select coalesce(nullif(batch_id, ''), id)::text as batch_id from job_emails
where org_id = $1 and mode = $2 and task_id = $3 and direction = 'out'
  and subject = $4 and created_at >= $5 and status <> 'stopped'
order by created_at
limit 1;

-- SetBatch puts the email that opened a batch into it once a second joins.
-- name: SetBatch :exec
update job_emails set batch_id = $2, updated_at = now()
where id = $1 and batch_id = '';

-- LatestSendAt is when the address's most recent scheduled or sent email
-- leaves, the slot the next one paces after.
-- name: LatestSendAt :one
select coalesce(max(send_at), 'epoch'::timestamptz)::timestamptz as latest from job_emails
where org_id = $1 and mode = $2 and lower(from_address) = lower($3) and direction = 'out'
  and status not in ('stopped', 'failed');

-- CountSendsBetween counts an address's emails leaving in a window, the
-- daily limit's measure.
-- name: CountSendsBetween :one
select count(*) from job_emails
where org_id = $1 and mode = $2 and lower(from_address) = lower($3) and direction = 'out'
  and status not in ('stopped', 'failed') and send_at >= $4 and send_at < $5;

-- EditJobEmail replaces a scheduled email's subject and body. It changes
-- nothing once the email started sending.
-- name: EditJobEmail :one
update job_emails set subject = $4, body_ciphertext = $5, body_html = false,
  edited_by = $6, edited_at = now(), updated_at = now()
where org_id = $1 and mode = $2 and id = $3 and status = 'scheduled'
returning *;

-- name: StopJobEmail :one
update job_emails set status = 'stopped', stopped_by = $4, updated_at = now()
where org_id = $1 and mode = $2 and id = $3 and status = 'scheduled'
returning *;

-- name: StopBatchEmails :many
update job_emails set status = 'stopped', stopped_by = $4, updated_at = now()
where org_id = $1 and mode = $2 and batch_id = $3 and status = 'scheduled'
returning *;

-- ClaimJobEmailSend moves a scheduled email to sending. A stopped email stays
-- stopped; a re-drive of one already sending finds it so.
-- name: ClaimJobEmailSend :one
update job_emails set status = 'sending', updated_at = now()
where id = $1 and status in ('scheduled', 'sending')
returning *;

-- name: RescheduleJobEmail :exec
update job_emails set send_at = $2, updated_at = now()
where id = $1 and status = 'scheduled';

-- name: MarkJobEmailSent :one
update job_emails set status = 'sent', message_id = $2, thread_id = $3,
  provider_message_id = $4, rfc_message_id = $5, from_address = $6,
  sent_at = $7, error = '', updated_at = now()
where id = $1 and status in ('scheduled', 'sending')
returning *;

-- name: MarkJobEmailFailed :one
update job_emails set status = 'failed', error = $2, updated_at = now()
where id = $1 and status in ('scheduled', 'sending')
returning *;

-- AdvanceJobEmailStatus records what happened after sending. Delivery never
-- overwrites a reply or a bounce, and nothing moves a stopped or failed email.
-- name: AdvanceJobEmailStatus :one
update job_emails set status = sqlc.arg(status)::text,
  delivered_at = case when sqlc.arg(status)::text = 'delivered' then coalesce(delivered_at, sqlc.arg(at)::timestamptz) else delivered_at end,
  error = case when sqlc.arg(error)::text <> '' then sqlc.arg(error)::text else error end,
  updated_at = now()
where id = sqlc.arg(id)::text and direction = 'out'
  and status in ('sent', 'delivered', 'replied')
  and not (status = 'replied' and sqlc.arg(status)::text = 'delivered')
returning *;

-- OutboundAnsweredBy is the email a reply names in In-Reply-To or
-- References. A Shadway-address send learns its Message-ID after it leaves,
-- on email_messages, so both places are read.
-- name: OutboundAnsweredBy :one
select e.* from job_emails e
where e.org_id = $1 and e.mode = $2 and e.direction = 'out'
  and (
    e.rfc_message_id = any(sqlc.arg(ids)::text[])
    or e.provider_message_id in (
      select m.provider_message_id from email_messages m
      where m.org_id = $1 and m.mode = $2 and m.provider_message_id <> ''
        and m.rfc_message_id = any(sqlc.arg(ids)::text[])
    )
  )
order by e.sent_at desc nulls last
limit 1;

-- LatestOutboundOnThread is the email a reply on the thread answers.
-- name: LatestOutboundOnThread :one
select * from job_emails
where org_id = $1 and mode = $2 and thread_id = $3 and direction = 'out'
  and status in ('sent', 'delivered', 'replied', 'bounced')
order by sent_at desc nulls last
limit 1;

-- LatestOutboundTo is the newest sent email from the address to a
-- recipient, the one a bounce notice in that inbox reports.
-- name: LatestOutboundTo :one
select * from job_emails
where org_id = $1 and mode = $2 and lower(from_address) = lower($3) and direction = 'out'
  and lower($4::text) = any (select lower(r) from unnest(recipients) r)
  and status in ('sent', 'delivered') and sent_at >= $5
order by sent_at desc
limit 1;

-- SenderStats counts one workspace's sending addresses over a window.
-- name: SenderStats :many
select lower(o.from_address)::text as address,
  count(*) filter (where o.status not in ('scheduled', 'sending', 'stopped', 'failed')) as sent,
  count(*) filter (where o.status = 'bounced') as bounced,
  count(*) filter (where o.status = 'replied') as replied,
  count(*) filter (where o.send_at >= sqlc.arg(today)::timestamptz and o.status not in ('stopped', 'failed')) as today
from job_emails o
where o.org_id = $1 and o.mode = $2 and o.direction = 'out' and o.created_at >= $3
group by lower(o.from_address);

-- DeliveryStats counts a workspace's emails over a window.
-- name: DeliveryStats :one
select
  count(*) filter (where e.status not in ('scheduled', 'sending', 'stopped', 'failed')) as sent,
  count(*) filter (where e.status in ('delivered', 'replied')) as delivered,
  count(*) filter (where e.status = 'bounced') as bounced,
  count(*) filter (where e.status = 'complained') as complained,
  count(*) filter (where e.status = 'bounced' and exists (
    select 1 from job_emails r where r.reply_to_email_id = e.id and r.direction = 'out'
  )) as bounced_fixed
from job_emails e
where e.org_id = $1 and e.mode = $2 and e.direction = 'out' and e.created_at >= $3;

-- name: GetEmailSettings :one
select * from email_settings where org_id = $1 and mode = $2;

-- name: UpsertEmailSettings :one
insert into email_settings (
  org_id, mode, hold_seconds, hours_start, hours_end, weekdays, daily_limit, audience, ai_line, updated_at, updated_by
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, now(), $10)
on conflict (org_id, mode) do update set
  hold_seconds = excluded.hold_seconds, hours_start = excluded.hours_start,
  hours_end = excluded.hours_end, weekdays = excluded.weekdays,
  daily_limit = excluded.daily_limit, audience = excluded.audience,
  ai_line = excluded.ai_line, updated_at = now(), updated_by = excluded.updated_by
returning *;

-- name: ListEmailSuppressions :many
select * from email_suppressions where org_id = $1 and mode = $2
order by created_at desc;

-- name: SuppressedAmong :many
select address from email_suppressions
where org_id = $1 and mode = $2 and address = any (sqlc.arg(addresses)::text[]);

-- name: AddEmailSuppression :one
insert into email_suppressions (org_id, mode, address, reason, added_by, source_email_id)
values ($1, $2, $3, $4, $5, $6)
on conflict (org_id, mode, address) do update set address = excluded.address
returning *;

-- name: RemoveEmailSuppression :execrows
delete from email_suppressions where org_id = $1 and mode = $2 and address = $3;

-- name: GetPersonSignature :one
select * from person_signatures where actor_id = $1;

-- name: UpsertPersonSignature :one
insert into person_signatures (actor_id, org_id, title, phone, updated_at)
values ($1, $2, $3, $4, now())
on conflict (actor_id) do update set title = excluded.title, phone = excluded.phone, updated_at = now()
returning *;

-- name: CountPersonSignatures :one
select count(*) from person_signatures
where org_id = $1 and (title <> '' or phone <> '');

-- ActorTimeZone is the time zone a person's browser reported at first run,
-- the zone emails to recipients with no zone of their own wait in.
-- name: ActorTimeZone :one
select d.time_zone from discoveries d
join federated_users f on f.external_user_id = d.user_id and f.organization_id = d.org_id
where f.actor_id = $1 and d.org_id = $2 and d.time_zone <> ''
limit 1;

-- name: CountWorkspacePeople :one
select count(*) from actors where org_id = $1 and mode = $2 and type = 'human';

-- ApprovedEmailDecision is the answer a person gave to the rule that held an
-- email, which may carry their edit of the draft ("Edit, then send").
-- name: ApprovedEmailDecision :one
select n.decision from operation_needs n
join operations o on o.id = n.operation_id
where o.execution_key = $1 and o.kind = 'rules.hold' and n.status = 'answered'
order by n.answered_at desc
limit 1;

-- EmailedBefore returns which of the addresses the workspace has sent an
-- email to or heard from before.
-- name: EmailedBefore :many
select distinct lower(coalesce(substring(a from '<([^>]+)>'), a))::text as address
from job_emails e, unnest(e.recipients || array[e.from_address]) a
where e.org_id = $1 and e.mode = $2
  and e.status in ('sent', 'delivered', 'replied', 'received')
  and lower(coalesce(substring(a from '<([^>]+)>'), a)) = any (sqlc.arg(addresses)::text[]);

-- OperationApprovalDecision is the answer to the approval an operation
-- asked, which may carry the person's edit of an email.
-- name: OperationApprovalDecision :one
select decision from operation_needs
where operation_id = $1 and status = 'answered'
order by answered_at desc
limit 1;
