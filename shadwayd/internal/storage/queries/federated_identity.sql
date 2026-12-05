-- Serialize first-use provisioning for one provider organization. PostgreSQL's
-- transaction-scoped advisory lock prevents concurrent requests from creating
-- orphan tenant rows before the unique binding is visible.
-- name: LockFederatedOrganization :exec
select pg_advisory_xact_lock(hashtextextended($1 || ':' || $2, 0));

-- name: GetFederatedOrganization :one
select o.* from federated_organizations f
join organizations o on o.id = f.organization_id
where f.provider = $1 and f.external_organization_id = $2;

-- name: InsertFederatedOrganization :exec
insert into federated_organizations (provider, external_organization_id, organization_id)
values ($1, $2, $3);

-- name: MintFederatedHumanActor :exec
insert into actors (id, org_id, mode, type, display_name)
values ($1, $2, $3, 'human', $4);

-- name: RenameFederatedActor :exec
-- Keeps a person's name current with the one their identity provider holds.
update actors set display_name = @display_name
where id = @id and type = 'human' and display_name <> @display_name;

-- name: UnnamedFederatedActors :many
-- People still named by their sign-in id: admission stored the id as the name
-- before it looked names up.
select a.id as actor_id, fu.external_user_id::text as user_id
from federated_users fu join actors a on a.id = fu.actor_id
where fu.provider = @provider and a.display_name = fu.external_user_id
order by a.id;

-- name: InsertFederatedUser :exec
insert into federated_users (provider, external_user_id, organization_id, actor_id)
values ($1, $2, $3, $4)
on conflict (provider, external_user_id, organization_id) do nothing;

-- name: GetFederatedUserActor :one
select actor_id from federated_users
where provider = $1 and external_user_id = $2 and organization_id = $3;

-- name: GetExternalOrganizationID :one
select external_organization_id from federated_organizations
where provider = $1 and organization_id = $2;
