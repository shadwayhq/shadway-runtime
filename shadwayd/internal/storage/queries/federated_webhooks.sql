-- name: RecordFederatedWebhookEvent :execrows
insert into federated_webhook_events (provider, event_id, event_type, payload_sha256)
values ($1, $2, $3, $4)
on conflict (provider, event_id) do nothing;
