-- email_domain_claims is Shadway's ownership record on a sending domain, taken
-- before any Resend call so two orgs cannot both provision the same domain in the
-- shared managed account. The domain is normalized by the caller before it
-- arrives here, so the primary key is canonical.

-- ClaimEmailDomain records ownership of a domain for one sender resource. Insert-
-- once: a conflict returns no row, and the caller re-reads to tell an idempotent
-- replay (same resource) from a genuine cross-tenant collision.
-- name: ClaimEmailDomain :one
insert into email_domain_claims (domain, org_id, mode, resource_id)
values ($1, $2, $3, $4)
on conflict (domain) do nothing
returning *;

-- name: GetEmailDomainClaim :one
select * from email_domain_claims where domain = $1;

-- DeleteEmailDomainClaimByResource drops a resource's domain claim on release, so
-- the domain is free to be claimed again.
-- name: DeleteEmailDomainClaimByResource :exec
delete from email_domain_claims where resource_id = $1;
