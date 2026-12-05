-- The call record people read: phone_calls' product columns, the transcript
-- document, notes, recordings and retention. See docs/CALLS.md.

-- GetPhoneCallForObserve locks the row a webhook concerns, found by the vendor
-- call id or, for an outbound call whose create response has not landed yet,
-- by the execution key echoed in the call's metadata.
-- name: GetPhoneCallForObserve :one
select * from phone_calls
where (provider_call_id = sqlc.arg(provider_call_id) and sqlc.arg(provider_call_id)::text <> '')
   or (operation_id = sqlc.arg(operation_id) and sqlc.arg(operation_id)::text <> '')
order by (provider_call_id = sqlc.arg(provider_call_id)) desc
limit 1
for update;

-- UpdateCallRecord writes the record columns. The store merges them under the
-- row lock (first timestamps win, later outcomes fill in), so this only
-- persists the merged values.
-- name: UpdateCallRecord :one
update phone_calls set
  provider_call_id = sqlc.arg(provider_call_id),
  status           = sqlc.arg(status),
  mandate_id       = sqlc.narg(mandate_id),
  contact_id       = sqlc.narg(contact_id),
  started_at       = sqlc.narg(started_at),
  ended_at         = sqlc.narg(ended_at),
  duration_ms      = sqlc.narg(duration_ms),
  end_reason       = sqlc.arg(end_reason),
  summary          = sqlc.arg(summary),
  voicemail        = sqlc.arg(voicemail),
  consent          = sqlc.arg(consent),
  consent_at_ms    = sqlc.narg(consent_at_ms),
  recording_status = sqlc.arg(recording_status),
  recording_source = sqlc.arg(recording_source),
  recording_next_at = sqlc.narg(recording_next_at),
  retain_until     = sqlc.narg(retain_until),
  updated_at       = now()
where operation_id = sqlc.arg(operation_id)
returning *;

-- InsertInboundCall records an inbound call at the answer decision, keyed by
-- the vendor's preallocated call id, which stays the same across the hook's
-- retries and becomes the call's id.
-- name: InsertInboundCall :one
insert into phone_calls (
  operation_id, org_id, mode, agent_id, phone_number_id, direction, status,
  provider_call_id, from_number, to_number, mandate_id, contact_id, consent
)
values (
  'inbound:' || sqlc.arg(provider_call_id)::text, sqlc.arg(org_id), sqlc.arg(mode),
  sqlc.narg(agent_id), sqlc.narg(phone_number_id), 'inbound', 'registered',
  sqlc.arg(provider_call_id), sqlc.arg(from_number), sqlc.arg(to_number),
  sqlc.narg(mandate_id), sqlc.narg(contact_id), sqlc.arg(consent)
)
on conflict (operation_id) do update set operation_id = phone_calls.operation_id
returning *;

-- name: GetCallByID :one
select * from phone_calls where org_id = $1 and mode = $2 and id = $3;

-- ListCalls pages a workspace's calls newest first, optionally narrowed to one
-- job, one person or one number. Each filter has its own partial index.
-- name: ListCalls :many
select * from phone_calls
where org_id = sqlc.arg(org_id) and mode = sqlc.arg(mode)
  and status <> 'attempting' and status <> 'rejected'
  and (sqlc.narg(mandate_id)::text is null or mandate_id = sqlc.narg(mandate_id))
  and (sqlc.narg(contact_id)::text is null or contact_id = sqlc.narg(contact_id))
  and (sqlc.narg(phone_number_id)::text is null or phone_number_id = sqlc.narg(phone_number_id))
  and (sqlc.narg(before_at)::timestamptz is null
       or (attempted_at, id) < (sqlc.narg(before_at)::timestamptz, sqlc.arg(before_id)::text))
order by attempted_at desc, id desc
limit sqlc.arg(row_limit);

-- CountCallTranscriptItems is how many items a call's stored transcript holds,
-- read without decoding the document. Null when there is none.
-- name: CountCallTranscriptItems :one
select jsonb_array_length(items)::integer from phone_call_transcripts where operation_id = $1;

-- name: GetCallTranscript :one
select * from phone_call_transcripts where operation_id = $1;

-- PutCallTranscript replaces a call's transcript document. An identical
-- redelivery changes nothing and returns no row, so it wakes no reader.
-- name: PutCallTranscript :one
insert into phone_call_transcripts (operation_id, items)
values (sqlc.arg(operation_id), sqlc.arg(items))
on conflict (operation_id) do update set
  items = excluded.items,
  version = phone_call_transcripts.version + 1,
  updated_at = now()
where phone_call_transcripts.items is distinct from excluded.items
returning *;

-- name: DeleteCallTranscript :exec
delete from phone_call_transcripts where operation_id = $1;

-- name: InsertCallNote :one
insert into phone_call_notes (id, operation_id, org_id, mode, author_actor_id, body, at_ms)
values ($1, $2, $3, $4, $5, $6, $7)
returning *;

-- name: ListCallNotes :many
select * from phone_call_notes where operation_id = $1 order by created_at, id;

-- name: MarkCallNoteDelivered :exec
update phone_call_notes set delivered_at = now() where id = $1 and delivered_at is null;

-- name: DeleteCallNotes :exec
delete from phone_call_notes where operation_id = $1;

-- NotifyCallChanged wakes every process streaming this call.
-- name: NotifyCallChanged :exec
select pg_notify('call_changed', sqlc.arg(payload)::text);

-- SetCallTakenOver stamps the person who took a call over, once.
-- name: SetCallTakenOver :one
update phone_calls set taken_over_by = $2, taken_over_at = now(), updated_at = now()
where operation_id = $1 and taken_over_by is null
returning *;

-- SetCallEndedBy stamps the person who ended a call, once.
-- name: SetCallEndedBy :exec
update phone_calls set ended_by = $2, updated_at = now()
where operation_id = $1 and ended_by is null;

-- ClaimDueRecordings leases recordings waiting to be copied. The lease is the
-- pushed-back next attempt time: a worker that dies mid-copy leaves the row to
-- be retried after it, never lost and never copied twice concurrently.
-- name: ClaimDueRecordings :many
update phone_calls set
  recording_next_at = sqlc.arg(lease_until),
  recording_attempts = recording_attempts + 1,
  updated_at = now()
where operation_id in (
  select due.operation_id from phone_calls due
  where due.recording_status = 'pending' and due.recording_next_at <= sqlc.arg(now)
  order by due.recording_next_at
  limit sqlc.arg(batch)
  for update skip locked
)
returning *;

-- ClaimDueVendorDeletes leases calls whose copy at the vendor must go: ended
-- before the cutoff without the person's agreement to record, or carrying a
-- protected value, and settled, so no poll still reads the call from the vendor.
-- An inbound call has no operation of its own, so having ended settles it.
-- name: ClaimDueVendorDeletes :many
update phone_calls set vendor_delete_next_at = sqlc.arg(lease_until), updated_at = now()
where operation_id in (
  select due.operation_id from phone_calls due
  left join operations op on op.execution_key = due.operation_id
  where due.vendor_deleted_at is null
    and due.provider_call_id <> ''
    and due.ended_at is not null and due.ended_at <= sqlc.arg(ended_before)
    and (due.sensitive or due.consent <> 'agreed')
    and (due.vendor_delete_next_at is null or due.vendor_delete_next_at <= sqlc.arg(now))
    and (op.id is null or op.status in ('completed', 'failed', 'canceled', 'indeterminate'))
  order by due.ended_at
  limit sqlc.arg(batch)
  for update of due skip locked
)
returning *;

-- name: SetVendorDeleted :exec
update phone_calls set vendor_deleted_at = sqlc.arg(deleted_at), vendor_delete_next_at = null, updated_at = now()
where operation_id = sqlc.arg(operation_id);

-- name: SetRecordingStored :exec
update phone_calls set
  recording_status = 'stored', recording_key = $2, recording_bytes = $3,
  recording_source = '', recording_next_at = null, updated_at = now()
where operation_id = $1 and recording_status = 'pending';

-- name: SetRecordingRetry :exec
update phone_calls set recording_next_at = $2, updated_at = now()
where operation_id = $1 and recording_status = 'pending';

-- name: SetRecordingFailed :exec
update phone_calls set
  recording_status = 'failed', recording_source = '', recording_next_at = null, updated_at = now()
where operation_id = $1 and recording_status = 'pending';

-- ListExpiredCallContent finds calls whose recording and transcript are past
-- their retention.
-- name: ListExpiredCallContent :many
select * from phone_calls
where retain_until is not null and retain_until <= sqlc.arg(now) and recording_status <> 'deleted'
order by retain_until
limit sqlc.arg(batch);

-- ForgetCallContent marks a call's recording and transcript deleted, keeping
-- the row, summary and timestamps so the job's history stays whole.
-- name: ForgetCallContent :exec
update phone_calls set
  recording_status = 'deleted', recording_key = '', recording_source = '',
  recording_next_at = null, updated_at = now()
where operation_id = $1;

-- name: GetPhoneSettings :one
select * from phone_settings where org_id = $1 and mode = $2;

-- name: UpsertPhoneSettings :one
insert into phone_settings (
  org_id, mode, record_calls, hours_start, hours_end, weekdays, voice_id, retention_days, updated_by
)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
on conflict (org_id, mode) do update set
  record_calls = excluded.record_calls,
  hours_start = excluded.hours_start,
  hours_end = excluded.hours_end,
  weekdays = excluded.weekdays,
  voice_id = excluded.voice_id,
  retention_days = excluded.retention_days,
  updated_by = excluded.updated_by,
  updated_at = now()
returning *;

-- MarkCallSensitive flags a call that carried a protected value, so neither its
-- recording nor its transcript is kept.
-- name: MarkCallSensitive :exec
update phone_calls set sensitive = true, updated_at = now() where operation_id = $1 and not sensitive;

-- OpenCallJobsForContact is up to two open jobs that called a contact, most
-- recent first. A second row means a callback could belong to either, so the
-- caller is not bound to a job.
-- name: OpenCallJobsForContact :many
select m.id, m.objective from phone_calls pc
join mandates m on m.id = pc.mandate_id
where pc.org_id = $1 and pc.mode = $2 and pc.contact_id = $3
  and m.status not in ('completed', 'failed', 'expired', 'canceled')
group by m.id, m.objective
order by max(pc.attempted_at) desc
limit 2;
