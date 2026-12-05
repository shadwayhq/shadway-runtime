-- Complete the delivery outbox introduced with events: leases fence stalled
-- dispatchers, error text supports operations, and endpoint deletion cancels
-- its pending deliveries rather than being blocked by the foreign key.
alter table webhook_deliveries add column lease_token text;
alter table webhook_deliveries add column lease_expires_at timestamptz;
alter table webhook_deliveries add column last_error text;
alter table webhook_deliveries add column delivered_at timestamptz;
alter table webhook_deliveries alter column next_attempt_at set default now();
update webhook_deliveries set next_attempt_at = created_at where next_attempt_at is null;

alter table webhook_deliveries drop constraint webhook_deliveries_endpoint_id_fkey;
alter table webhook_deliveries add constraint webhook_deliveries_endpoint_id_fkey
  foreign key (endpoint_id) references webhook_endpoints (id) on delete cascade;
alter table webhook_deliveries drop constraint webhook_deliveries_event_id_fkey;
alter table webhook_deliveries add constraint webhook_deliveries_event_id_fkey
  foreign key (event_id) references events (id) on delete cascade;
