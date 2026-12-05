-- name: PeopleWithPhotos :many
-- The people in a workspace, with their photo where they have one.
select fu.external_user_id::text as user_id, a.id as actor_id, a.display_name,
       p.object_key, p.content_type, p.source, p.updated_at as photo_updated_at
from federated_users fu
join actors a on a.id = fu.actor_id
left join person_photos p on p.actor_id = a.id
where fu.organization_id = @org_id and fu.provider = 'clerk'
  and (@after::text = '' or a.id > @after::text)
order by a.id
limit @row_limit;

-- name: PersonActor :one
-- A person's actor in a workspace, by sign-in user id.
select actor_id from federated_users
where organization_id = @org_id and provider = 'clerk' and external_user_id = @user_id;

-- name: GetPersonPhoto :one
select * from person_photos where actor_id = @actor_id;

-- name: UpsertPersonPhoto :one
-- Sets a person's photo and returns the object it replaced, if any, so the
-- caller can delete it. A mailbox photo never replaces an upload: the where
-- clause turns that write into a no-op that returns no row.
with prior as (
  select pp.object_key from person_photos pp where pp.actor_id = @actor_id
), saved as (
  insert into person_photos (actor_id, org_id, object_key, content_type, size_bytes, source, updated_at)
  values (@actor_id, @org_id, @object_key, @content_type, @size_bytes, @source, now())
  on conflict (actor_id) do update set
    object_key = excluded.object_key, content_type = excluded.content_type,
    size_bytes = excluded.size_bytes, source = excluded.source, updated_at = now()
  where person_photos.source <> 'upload' or excluded.source = 'upload'
  returning person_photos.actor_id
)
select saved.actor_id, coalesce((select object_key from prior), '')::text as replaced_key from saved;

-- name: DeletePersonPhoto :one
delete from person_photos where actor_id = @actor_id returning object_key;

-- name: MemberWithPhoto :one
-- One person in a workspace, with their photo where they have one.
select fu.external_user_id::text as user_id, a.id as actor_id, a.display_name,
       p.object_key, p.content_type, p.source, p.updated_at as photo_updated_at
from federated_users fu
join actors a on a.id = fu.actor_id
left join person_photos p on p.actor_id = a.id
where fu.organization_id = @org_id and fu.provider = 'clerk' and fu.external_user_id = @user_id;

-- name: ConnectedMailboxes :many
-- Every active mailbox with the person who connected it, for reading their
-- photos once.
select org_id, attributes from managed_resources
where resource_type = 'email_inbox' and status = 'active' and mode = 'live'
  and attributes->>'connected_by' is not null and attributes->>'connection_id' is not null
order by created_at;
