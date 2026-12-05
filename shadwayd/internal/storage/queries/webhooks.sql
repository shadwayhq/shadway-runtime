-- Webhook endpoints. The signing secret is stored encrypted (never in the
-- clear, never returned after creation) and is the only column readable solely
-- through the cipher. Delivery itself lands in a later phase; here we manage the
-- endpoint configuration, delivery health, and its secret's lifecycle.

-- name: InsertWebhookEndpoint :one
insert into webhook_endpoints (id, org_id, mode, url, subscribed_events, secret_ciphertext, metadata)
values ($1, $2, $3, $4, $5, $6, $7)
returning *;

-- name: GetWebhookEndpoint :one
select * from webhook_endpoints where id = $1 and org_id = $2 and mode = $3;

-- GetWebhookEndpointForUpdate locks the row so a partial update reads the
-- current values, coalesces the patch over them, and writes back without an
-- interleaving writer.
-- name: GetWebhookEndpointForUpdate :one
select * from webhook_endpoints where id = $1 and org_id = $2 and mode = $3 for update;

-- name: UpdateWebhookEndpoint :one
update webhook_endpoints
set url = $4, subscribed_events = $5, status = $6, metadata = $7,
    consecutive_failures = case when $6 = 'enabled' then 0 else consecutive_failures end,
    disabled_at = case when $6 = 'enabled' then null else disabled_at end,
    updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- RotateWebhookEndpointSecret installs a new secret and keeps the previous one
-- valid until the grace deadline, so signatures made with the old secret still
-- verify while receivers roll over.
-- name: RotateWebhookEndpointSecret :one
update webhook_endpoints
set prev_secret_ciphertext = secret_ciphertext,
    prev_secret_expires_at = $4,
    secret_ciphertext = $5,
    updated_at = now()
where id = $1 and org_id = $2 and mode = $3
returning *;

-- DeleteWebhookEndpoint removes the endpoint and cascades its pending delivery
-- rows. A hard delete gives DELETE its plain meaning: no future event can target it.
-- name: DeleteWebhookEndpoint :one
delete from webhook_endpoints where id = $1 and org_id = $2 and mode = $3
returning id;

-- ListWebhookEndpoints returns a page newest first over a stable (created_at, id)
-- keyset.
-- name: ListWebhookEndpoints :many
select * from webhook_endpoints
where org_id = $1 and mode = $2
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $3;
