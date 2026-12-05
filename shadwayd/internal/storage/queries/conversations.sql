-- Contacts, conversations, and their messages: the org's record of who it
-- talks to outside the workspace, and the inbound routing queue.

-- FindContactIdentity resolves a canonical address to the contact it belongs
-- to within one tenant scope.
-- name: FindContactIdentity :one
select * from contact_identities
where org_id = $1 and mode = $2 and kind = $3 and value = $4;

-- name: InsertContact :one
insert into contacts (id, org_id, mode, display_name)
values ($1, $2, $3, $4)
returning *;

-- InsertContactIdentity records an address as claimed. A concurrent insert of
-- the same address wins; the caller re-reads it.
-- name: InsertContactIdentity :execrows
insert into contact_identities (id, org_id, mode, contact_id, kind, value, first_seen_at)
values ($1, $2, $3, $4, $5, $6, $7)
on conflict (org_id, mode, kind, value) do nothing;

-- name: ListContactIdentities :many
select * from contact_identities where contact_id = $1 order by created_at, id;

-- name: GetContact :one
select * from contacts where id = $1 and org_id = $2 and mode = $3;

-- UpsertConversation returns the thread between a contact address and a
-- workspace number, creating it on first contact.
-- name: UpsertConversation :one
insert into conversations (id, org_id, mode, contact_id, channel, phone_number_id,
                           workspace_address, contact_address)
values ($1, $2, $3, $4, $5, $6, $7, $8)
on conflict (org_id, mode, channel, workspace_address, contact_address)
do update set updated_at = conversations.updated_at
returning *;

-- name: GetConversation :one
select * from conversations where id = $1 and org_id = $2 and mode = $3;

-- GetConversationByID reads a conversation by id alone, for the router, which
-- only ever holds ids it read from this database.
-- name: GetConversationByID :one
select * from conversations where id = $1;

-- GetPhoneNumberForSender resolves a sender number within one tenant scope,
-- so an outbound send can only open a thread on the tenant's own number.
-- name: GetPhoneNumberForSender :one
select * from phone_numbers where e164 = $1 and org_id = $2 and mode = $3 and e164 <> '';

-- name: ListContactConversations :many
select * from conversations
where contact_id = $1 and org_id = $2 and mode = $3
order by last_message_at desc nulls last, id desc;

-- SetConversationConsent records a carrier consent change. A stale keyword
-- (older than the last change) is ignored, since deliveries are unordered.
-- name: SetConversationConsent :execrows
update conversations
set consent = sqlc.arg('consent')::text, consent_changed_at = sqlc.arg('at')::timestamptz,
    updated_at = now()
where id = sqlc.arg('id')::text
  and (consent_changed_at is null or consent_changed_at <= sqlc.arg('at')::timestamptz);

-- InsertConversationMessage appends one message. The vendor id is unique, so
-- a redelivered webhook inserts nothing and the caller sees ErrNoRows.
-- name: InsertConversationMessage :one
insert into conversation_messages (id, org_id, mode, conversation_id, direction, provider_message_id,
                                   body, body_withheld, media, parts, keyword, group_thread, mandate_id,
                                   delivery_status, occurred_at, route_status, next_attempt_at)
values (sqlc.arg('id'), sqlc.arg('org_id'), sqlc.arg('mode'), sqlc.arg('conversation_id'),
        sqlc.arg('direction'), sqlc.arg('provider_message_id'), sqlc.arg('body'), sqlc.arg('body_withheld'), sqlc.arg('media'),
        sqlc.narg('parts'), sqlc.arg('keyword'), sqlc.arg('group_thread'), sqlc.narg('mandate_id'),
        sqlc.narg('delivery_status'),
        sqlc.arg('occurred_at'), sqlc.narg('route_status'), sqlc.narg('next_attempt_at'))
on conflict (provider_message_id) do nothing
returning *;

-- name: TouchConversation :exec
update conversations
set last_message_at = greatest(coalesce(last_message_at, sqlc.arg('at')::timestamptz), sqlc.arg('at')::timestamptz),
    updated_at = now()
where id = sqlc.arg('id')::text;

-- ListConversationMessages returns a thread's messages newest first,
-- resuming strictly after the (occurred_at, id) cursor when set, so
-- messages that share a timestamp are neither skipped nor repeated.
-- name: ListConversationMessages :many
select * from conversation_messages
where conversation_id = sqlc.arg('conversation_id')::text
  and (sqlc.narg('cursor_at')::timestamptz is null
       or (occurred_at, id) < (sqlc.narg('cursor_at')::timestamptz, sqlc.narg('cursor_id')::text))
order by occurred_at desc, id desc
limit sqlc.arg('lim');

-- SetDeliveryStatus records a terminal delivery status for an outbound message.
-- name: SetDeliveryStatus :execrows
update conversation_messages set delivery_status = $2
where provider_message_id = $1 and direction = 'outbound';

-- ClaimInboundMessage leases the next due inbound message whose thread has
-- nothing earlier still pending and nothing else in flight, so one
-- conversation is routed by one worker at a time, in order. Locking the
-- conversation row with skip locked keeps two concurrent claims from both
-- passing the in-flight check. The lease token fences the settle.
-- name: ClaimInboundMessage :one
with candidate as (
  select cm.id from conversation_messages cm
  join conversations c on c.id = cm.conversation_id
  where cm.route_status = 'pending'
    and cm.next_attempt_at <= sqlc.arg('now')::timestamptz
    and (cm.lease_expires_at is null or cm.lease_expires_at < sqlc.arg('now')::timestamptz)
    and not exists (
      select 1 from conversation_messages o
      where o.conversation_id = cm.conversation_id and o.route_status = 'pending' and o.id <> cm.id
        and ((o.lease_expires_at is not null and o.lease_expires_at >= sqlc.arg('now')::timestamptz)
             or (o.occurred_at, o.id) < (cm.occurred_at, cm.id)))
  order by cm.next_attempt_at, cm.occurred_at
  limit 1
  for update of cm, c skip locked
)
update conversation_messages m
set attempts = m.attempts + 1, lease_token = sqlc.arg('lease_token')::text,
    lease_expires_at = sqlc.arg('lease_until')::timestamptz
from candidate where m.id = candidate.id
returning m.*;

-- SettleInboundMessage records one routing attempt's outcome and releases
-- the lease. route_status 'pending' with a next_attempt_at schedules a retry.
-- name: SettleInboundMessage :execrows
update conversation_messages
set route_status = sqlc.arg('route_status')::text,
    route_disposition = sqlc.narg('route_disposition')::text,
    mandate_id = coalesce(sqlc.narg('mandate_id')::text, mandate_id),
    last_error = sqlc.narg('last_error')::text,
    routed_at = case when sqlc.arg('route_status')::text = 'pending' then null else sqlc.arg('now')::timestamptz end,
    next_attempt_at = coalesce(sqlc.narg('next_attempt_at')::timestamptz, next_attempt_at),
    lease_token = null, lease_expires_at = null
where id = sqlc.arg('id')::text and lease_token = sqlc.arg('lease_token')::text and route_status = 'pending';

-- LinkConversationJob records that a job took part in a conversation, and
-- bumps its activity so recency ordering reflects the latest exchange.
-- name: LinkConversationJob :exec
insert into conversation_jobs (conversation_id, mandate_id, org_id, mode, role, linked_at, last_active_at)
values (sqlc.arg('conversation_id'), sqlc.arg('mandate_id'), sqlc.arg('org_id'), sqlc.arg('mode'),
        sqlc.arg('role'), sqlc.arg('at'), sqlc.arg('at'))
on conflict (conversation_id, mandate_id)
do update set last_active_at = greatest(conversation_jobs.last_active_at, excluded.last_active_at);

-- ListConversationJobs returns the jobs linked to a conversation with their
-- current status, most recently active first — the routing candidates.
-- name: ListConversationJobs :many
select cj.mandate_id, cj.role, cj.linked_at, cj.last_active_at, m.status, m.agent_id, m.updated_at
from conversation_jobs cj
join mandates m on m.id = cj.mandate_id
where cj.conversation_id = $1
order by cj.last_active_at desc
limit 20;

-- ListJobConversations returns the conversations a job took part in, for the
-- job timeline.
-- name: ListJobConversations :many
select c.* from conversation_jobs cj
join conversations c on c.id = cj.conversation_id
where cj.mandate_id = $1 and cj.org_id = $2 and cj.mode = $3
order by cj.last_active_at desc;

-- ListContactOpenJobs returns running jobs linked to any of a contact's
-- conversations: the only jobs an intake job may hand the contact to.
-- name: ListContactOpenJobs :many
select distinct on (m.id) m.id, m.objective, m.status, cj.last_active_at
from conversation_jobs cj
join conversations c on c.id = cj.conversation_id
join mandates m on m.id = cj.mandate_id
where c.contact_id = $1 and m.org_id = $2 and m.mode = $3
  and m.status not in ('completed', 'failed', 'expired', 'canceled')
order by m.id, cj.last_active_at desc;

-- CountIntakeRepliesSince counts texts intake jobs sent on a conversation
-- since a cutoff, the auto-reply rate limit's input.
-- name: CountIntakeRepliesSince :one
select count(*)::integer from conversation_messages cm
join conversation_jobs cj on cj.conversation_id = cm.conversation_id and cj.mandate_id = cm.mandate_id
where cm.conversation_id = $1 and cm.direction = 'outbound' and cj.role = 'intake' and cm.occurred_at >= $2;

-- CountIntakeJobsSince counts intake jobs a tenant started since a cutoff.
-- name: CountIntakeJobsSince :one
select count(*)::integer from conversation_jobs
where org_id = $1 and mode = $2 and role = 'intake' and linked_at >= $3;

-- HasConversationHandoff reports whether, since a cutoff, the conversation
-- was handed to a job other than the given one or raised to a person: the
-- facts that make "we'll follow up" true.
-- name: HasConversationHandoff :one
select coalesce(exists (
  select 1 from conversation_jobs
  where conversation_id = sqlc.arg('conversation_id')::text and mandate_id <> sqlc.arg('mandate_id')::text
    and linked_at >= sqlc.arg('since')::timestamptz
) or exists (
  select 1 from attention_items
  where conversation_id = sqlc.arg('conversation_id')::text and updated_at >= sqlc.arg('since')::timestamptz
), false)::boolean as handed_off;

-- FindMandateByOrigin finds a job the runtime already opened for an origin
-- (an inbound message, an intake handoff), so a retry reuses it instead of
-- opening a second. The origin is written into the job's metadata at create.
-- name: FindMandateByOrigin :one
select id from mandates
where org_id = sqlc.arg('org_id')::text and mode = sqlc.arg('mode')::text
  and metadata ->> 'shadway_origin' = sqlc.arg('origin')::text
limit 1;

-- IsWorkspaceNumber reports whether an address is one of any workspace's own
-- numbers, so two Shadway numbers texting each other never auto-answer.
-- name: IsWorkspaceNumber :one
select exists (select 1 from phone_numbers where e164 = $1 and e164 <> '');

-- ListContacts returns a page of contacts, newest first.
-- name: ListContacts :many
select * from contacts
where org_id = sqlc.arg('org_id')::text and mode = sqlc.arg('mode')::text
  and (sqlc.narg('cursor_at')::timestamptz is null
       or (created_at, id) < (sqlc.narg('cursor_at')::timestamptz, sqlc.narg('cursor_id')::text))
order by created_at desc, id desc
limit sqlc.arg('lim');

-- MissingProviderMessageIDs returns the vendor message ids in the input that
-- no conversation message holds: inbound texts whose webhook never arrived.
-- name: MissingProviderMessageIDs :many
select candidate::text from unnest(sqlc.arg('ids')::text[]) as candidate
where not exists (select 1 from conversation_messages where provider_message_id = candidate);
