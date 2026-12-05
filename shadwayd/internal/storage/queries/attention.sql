-- Attention items: org-scoped things that need a person and no job owns.

-- RaiseAttentionItem opens an item for a conversation, or folds a new message
-- into the one already open. An empty message id means the conversation's
-- latest inbound message, which is what an escalation from a job is about. inserted is true only for a new item, the only
-- case that notifies people.
-- name: RaiseAttentionItem :one
insert into attention_items (id, org_id, mode, kind, conversation_id, message_id, summary)
values (sqlc.arg('id'), sqlc.arg('org_id'), sqlc.arg('mode'), sqlc.arg('kind'),
        sqlc.arg('conversation_id')::text,
        coalesce(nullif(sqlc.arg('message_id')::text, ''),
                 (select m.id from conversation_messages m
                  where m.conversation_id = sqlc.arg('conversation_id')::text and m.direction = 'inbound'
                  order by m.occurred_at desc, m.id desc limit 1)),
        sqlc.arg('summary'))
on conflict (conversation_id) where status = 'open'
do update set message_id = excluded.message_id, summary = excluded.summary,
              message_count = attention_items.message_count + 1, updated_at = now()
returning *, (xmax = 0) as inserted;

-- EnqueueAttentionDeliveries emails an item to the workspace's members. An
-- item needs a person the way an approval does, so it follows each person's
-- approvals preference: anyone who has not turned approval emails off.
-- name: EnqueueAttentionDeliveries :exec
insert into notification_deliveries (id, org_id, attention_item_id, user_id, kind)
select 'ntf_' || upper(substr(md5('attention:' || sqlc.arg('attention_item_id')::text || ':' || fu.external_user_id), 1, 26)),
       fu.organization_id, sqlc.arg('attention_item_id')::text, fu.external_user_id, sqlc.arg('kind')::text
from federated_users fu
left join notification_preferences np
  on np.org_id = fu.organization_id and np.user_id = fu.external_user_id
where fu.organization_id = sqlc.arg('org_id')::text and coalesce(np.approvals, 'all') <> 'off'
on conflict (attention_item_id, user_id) where attention_item_id is not null do nothing;

-- ListAttentionItems returns a page of items, newest activity first.
-- name: ListAttentionItems :many
select a.*, c.contact_address, c.workspace_address, c.contact_id
from attention_items a
join conversations c on c.id = a.conversation_id
where a.org_id = sqlc.arg('org_id')::text and a.mode = sqlc.arg('mode')::text
  and (sqlc.narg('status')::text is null or a.status = sqlc.narg('status')::text)
  and (sqlc.narg('cursor_at')::timestamptz is null
       or (a.updated_at, a.id) < (sqlc.narg('cursor_at')::timestamptz, sqlc.narg('cursor_id')::text))
order by a.updated_at desc, a.id desc
limit sqlc.arg('lim');

-- ResolveAttentionItem closes an open item.
-- name: ResolveAttentionItem :one
update attention_items
set status = 'resolved', resolved_by = sqlc.arg('resolved_by')::text,
    resolved_at = sqlc.arg('at')::timestamptz, updated_at = sqlc.arg('at')::timestamptz
where id = sqlc.arg('id')::text and org_id = sqlc.arg('org_id')::text and mode = sqlc.arg('mode')::text
  and status = 'open'
returning *;

-- name: GetAttentionItem :one
select a.*, c.contact_address, c.workspace_address, c.contact_id
from attention_items a
join conversations c on c.id = a.conversation_id
where a.id = $1 and a.org_id = $2 and a.mode = $3;
