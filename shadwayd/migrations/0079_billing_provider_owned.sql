-- Metronome owns contracts, credits, balances and invoices; Stripe owns payment
-- collection. Shadway keeps only what it needs to meter usage and to gate new
-- work: the customer mapping and a cached copy of the provider state. This
-- retires the local funding ledger, dispatch reservations, webhook inbox and
-- the command workflows that re-implemented provider features locally.

drop table if exists usage_reservations;
drop function if exists protect_usage_reservation();
drop function if exists protect_reservation_dispatch();
drop table if exists billing_rate_snapshots;
drop table if exists billing_state_cache;
drop table if exists billing_webhook_events;
drop function if exists protect_billing_webhook_evidence();
drop function if exists protect_billing_webhook_handoff();

-- billing_commands stays as the idempotency record for human billing mutations
-- (plan changes, top-ups, recipients, model connections, Sandbox activation).
-- The workflow-specific evidence guards go with the workflows.
drop trigger if exists purchase_dispatch_immutable on billing_commands;
drop trigger if exists customer_provision_evidence_immutable on billing_commands;
drop trigger if exists paid_activation_evidence_immutable on billing_commands;
drop trigger if exists paid_cancellation_evidence_immutable on billing_commands;
drop function if exists protect_purchase_dispatch();
drop function if exists protect_customer_provision_evidence();
drop function if exists protect_paid_activation_evidence();
drop function if exists protect_paid_cancellation_evidence();
drop index if exists billing_commands_pending;
drop index if exists billing_commands_reconciliation;

-- Customers are created before the contract, and either provider call can fail
-- independently, so both IDs fill in as each step lands.
alter table billing_accounts
 alter column metronome_customer_id drop not null,
 drop column collection_mode,
 drop column collection_enabled,
 drop column export_enabled,
 drop column paid_through,
 drop column payment_hold,
 drop column funding_hold,
 -- Net balance in USD cents across credits, commits and draft usage. Null until
 -- the first sync; unknown never blocks, so a new account is not locked out by
 -- provider latency.
 add column balance_cents numeric,
 add column delinquent boolean not null default false,
 -- An open or lost chargeback pauses live work until the dispute is won.
 add column payment_hold boolean not null default false,
 add column payment_method boolean not null default false,
 add column period_ends_at timestamptz,
 add column synced_at timestamptz,
 add column sync_requested_at timestamptz default now(),
 add column sync_lease_until timestamptz,
 add column sync_error text not null default '',
 add column usage_exported_at timestamptz,
 add column usage_blocked boolean not null generated always as
  (contract_id is not null and (delinquent or payment_hold or coalesce(balance_cents, 1) <= 0)) stored;

create index billing_accounts_sync_requested on billing_accounts (sync_requested_at)
 where sync_requested_at is not null;

-- Export payloads are derived deterministically from immutable usage rows, so a
-- frozen copy adds nothing. Rows that can never be billed (operational meters,
-- customer-keyed inference, unenrolled organizations) are skipped, not left to
-- age into quarantine.
drop trigger if exists billing_export_payload_immutable on billing_outbox;
drop function if exists protect_billing_export_payload();
alter table billing_outbox
 drop column prepared_payload,
 drop constraint billing_outbox_state_check,
 add constraint billing_outbox_state_check check (state in ('pending', 'delivered', 'skipped', 'quarantined'));

-- Phone number rentals are organization-level charges with no mandate.
alter table usage_records alter column mandate_id drop not null;
