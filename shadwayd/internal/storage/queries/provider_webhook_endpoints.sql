-- provider_webhook_endpoints holds the one webhook endpoint Shadway registers per
-- provider account (account = 'platform' today). The singleton reconciler creates
-- the row, locks it, reconciles the endpoint at the provider, and seals the
-- provider id and signing secret back onto it.

-- EnsureProviderWebhookEndpoint materializes the singleton row so it can be locked
-- and reconciled. Insert-once: concurrent callers converge on one row.
-- name: EnsureProviderWebhookEndpoint :exec
insert into provider_webhook_endpoints (provider, account)
values ($1, $2)
on conflict (provider, account) do nothing;

-- GetProviderWebhookEndpointForUpdate locks the singleton row for the duration of
-- the reconcile, serializing concurrent ensures through Postgres.
-- name: GetProviderWebhookEndpointForUpdate :one
select * from provider_webhook_endpoints
where provider = $1 and account = $2
for update;

-- name: GetProviderWebhookEndpoint :one
select * from provider_webhook_endpoints where provider = $1 and account = $2;

-- name: UpdateProviderWebhookEndpoint :one
update provider_webhook_endpoints
set url = $3, external_ref_ciphertext = $4, secret_ciphertext = $5, updated_at = now()
where provider = $1 and account = $2
returning *;
