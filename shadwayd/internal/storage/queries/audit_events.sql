-- name: InsertAuditEvent :exec
insert into audit_events (
  id, org_id, mode, action, operation_id, target_type, target_id,
  actor_type, actor_user_id, actor_id, api_key_id, ip, user_agent, request_id, status
) values (
  sqlc.arg('id'), sqlc.arg('org_id'), sqlc.arg('mode'), sqlc.arg('action'), sqlc.arg('operation_id'),
  sqlc.arg('target_type'), sqlc.narg('target_id'), sqlc.arg('actor_type'), sqlc.narg('actor_user_id'),
  sqlc.narg('actor_id'), sqlc.narg('api_key_id'), sqlc.narg('ip'), sqlc.narg('user_agent'),
  sqlc.arg('request_id'), sqlc.arg('status')
);

-- ListAuditEvents returns a page newest first under the shared (created_at, id)
-- keyset cursor. actions are exact matches and action_prefixes match by
-- prefix; a row passes when both lists are empty (null counts as empty) or
-- it matches an entry in either.
-- actor matches either kind of actor id, since Clerk user ids and API key ids
-- cannot collide. The caller asks for one extra row to learn whether another
-- page exists.
-- name: ListAuditEvents :many
select e.id, e.action, e.target_type, e.target_id, e.actor_type, e.actor_user_id,
       e.api_key_id, k.name as api_key_name, e.ip, e.request_id, e.created_at
from audit_events e
left join api_keys k on k.id = e.api_key_id
where e.org_id = sqlc.arg('org_id')
  and e.mode = sqlc.arg('mode')
  and (
    (coalesce(cardinality(sqlc.arg('actions')::text[]), 0) = 0
     and coalesce(cardinality(sqlc.arg('action_prefixes')::text[]), 0) = 0)
    or e.action = any(sqlc.arg('actions')::text[])
    or exists (select 1 from unnest(sqlc.arg('action_prefixes')::text[]) p where starts_with(e.action, p))
  )
  and (
    sqlc.narg('actor')::text is null
    or e.actor_user_id = sqlc.narg('actor')::text
    or e.api_key_id = sqlc.narg('actor')::text
  )
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (e.created_at, e.id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by e.created_at desc, e.id desc
limit sqlc.arg('limit');
