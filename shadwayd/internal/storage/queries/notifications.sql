-- Email notifications: per-person preferences and the delivery outbox the
-- notify dispatcher drains.

-- name: GetNotificationPreferences :one
select approvals, task_finished, task_failed, approval_digest, updated_at
from notification_preferences
where org_id = $1 and user_id = $2;

-- name: PutNotificationPreferences :one
insert into notification_preferences (org_id, user_id, approvals, task_finished, task_failed, approval_digest, updated_at)
values ($1, $2, $3, $4, $5, $6, now())
on conflict (org_id, user_id) do update
set approvals = excluded.approvals, task_finished = excluded.task_finished,
    task_failed = excluded.task_failed, approval_digest = excluded.approval_digest, updated_at = now()
returning approvals, task_finished, task_failed, approval_digest, updated_at;

-- ReserveNotificationTest records a test send unless the person sent one after
-- the cutoff. Zero affected rows means the caller is rate limited.
-- name: ReserveNotificationTest :execrows
insert into notification_test_sends (org_id, user_id, sent_at)
values (sqlc.arg('org_id'), sqlc.arg('user_id'), sqlc.arg('now'))
on conflict (org_id, user_id) do update set sent_at = excluded.sent_at
where notification_test_sends.sent_at <= sqlc.arg('cutoff')::timestamptz;

-- EnqueueNotificationDeliveries fans one event out to the workspace members
-- whose preference for this kind matches: 'all', or 'mine' when they created
-- the task. The coalesce defaults must match notification_preferences' column
-- defaults, because a person with no row has never changed anything. The id is
-- deterministic and the pair is unique, so an idempotent re-append is harmless.
-- An approval's email waits 90 seconds: the app shows the question first, and
-- one answered there in that time is skipped at claim instead of mailed.
-- name: EnqueueNotificationDeliveries :exec
insert into notification_deliveries (id, org_id, event_id, user_id, kind, next_attempt_at)
select 'ntf_' || upper(substr(md5(sqlc.arg('event_id')::text || ':' || fu.external_user_id), 1, 26)),
       fu.organization_id, sqlc.arg('event_id')::text, fu.external_user_id, sqlc.arg('kind')::text,
       case when sqlc.arg('kind')::text = 'approval' then now() + interval '90 seconds' else now() end
from federated_users fu
join mandates m on m.id = sqlc.arg('mandate_id')::text and m.org_id = fu.organization_id
left join notification_preferences np
  on np.org_id = fu.organization_id and np.user_id = fu.external_user_id
cross join lateral (
  select case sqlc.arg('kind')::text
    when 'approval' then coalesce(np.approvals, 'all')
    when 'task_finished' then coalesce(np.task_finished, 'off')
    when 'task_failed' then coalesce(np.task_failed, 'mine')
    else 'off'
  end as level
) pref
where fu.provider = 'clerk'
  and fu.organization_id = sqlc.arg('org_id')::text
  and (pref.level = 'all' or (pref.level = 'mine' and m.created_by = fu.actor_id))
  -- A question with no route belongs to the person who started its job.
  and (not sqlc.arg('owner_only')::bool or m.created_by = fu.actor_id)
on conflict (event_id, user_id) do nothing;

-- ClaimNotificationDelivery leases one due delivery and returns everything the
-- dispatcher needs to render it. A delivery describes an event (with its
-- mandate) or an attention item (with its conversation), never both. The lease
-- token fences every settle, so a stalled dispatcher cannot overwrite a later
-- attempt. approval_status is the approval's current state, so an approval
-- resolved before its email went out is skipped rather than mailed; likewise
-- attention_status for an item someone already resolved.
-- name: ClaimNotificationDelivery :one
with candidate as (
  select nd.id from notification_deliveries nd
  where nd.status = 'pending'
    and nd.next_attempt_at <= sqlc.arg('now')::timestamptz
    and (nd.lease_expires_at is null or nd.lease_expires_at < sqlc.arg('now')::timestamptz)
  order by nd.next_attempt_at, nd.created_at
  limit 1 for update skip locked
), claimed as (
  update notification_deliveries d
  set attempts = d.attempts + 1, lease_token = sqlc.arg('lease_token')::text,
      lease_expires_at = sqlc.arg('lease_until')::timestamptz, updated_at = sqlc.arg('now')::timestamptz
  from candidate where d.id = candidate.id
  returning d.id, d.org_id, d.event_id, d.attention_item_id, d.user_id, d.kind, d.attempts
)
select c.id, c.org_id, c.event_id, c.attention_item_id, c.user_id, c.kind, c.attempts,
       e.mandate_id, e.data, o.name as org_name, m.objective,
       a.status as approval_status, starter.external_user_id as starter_user,
       ai.status as attention_status, ai.summary as attention_summary,
       ai.message_count as attention_message_count,
       cv.contact_address, cv.workspace_address, cm.body as message_body,
       cm.body_withheld as message_withheld
from claimed c
join organizations o on o.id = c.org_id
left join events e on e.id = c.event_id
left join mandates m on m.id = e.mandate_id
left join approvals a on c.kind in ('approval', 'decision_outside') and a.id = e.data -> 'approval' ->> 'id'
left join federated_users starter on starter.actor_id = m.created_by and starter.organization_id = m.org_id and starter.provider = 'clerk'
left join attention_items ai on ai.id = c.attention_item_id
left join conversations cv on cv.id = ai.conversation_id
left join conversation_messages cm on cm.id = ai.message_id;

-- SettleNotificationDelivery records an attempt's outcome and releases the
-- lease. status 'pending' with a next_attempt_at schedules a retry.
-- name: SettleNotificationDelivery :execrows
update notification_deliveries
set status = sqlc.arg('status')::text,
    last_error = sqlc.narg('last_error')::text,
    sent_at = case when sqlc.arg('status')::text = 'sent' then sqlc.arg('now')::timestamptz else sent_at end,
    next_attempt_at = coalesce(sqlc.narg('next_attempt_at')::timestamptz, next_attempt_at),
    lease_token = null, lease_expires_at = null, updated_at = sqlc.arg('now')::timestamptz
where id = sqlc.arg('id')::text and lease_token = sqlc.arg('lease_token')::text and status = 'pending';

-- EnqueueOutsideDelivery queues the email that puts a job's question to
-- someone outside the workspace. user_id names the address, not a member.
-- name: EnqueueOutsideDelivery :exec
insert into notification_deliveries (id, org_id, event_id, user_id, kind)
values (sqlc.arg('id'), sqlc.arg('org_id'), sqlc.arg('event_id'), sqlc.arg('user_id'), 'decision_outside')
on conflict (event_id, user_id) do nothing;
