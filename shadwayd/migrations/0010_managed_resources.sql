-- Managed resource provisioning. Shadway provisions and
-- operates provider-side resources — inboxes, browser capacity, phone numbers,
-- calling configuration, SMS senders — on the customer's behalf. These records
-- are private backend state: provider identities, credentials, and resource
-- assignments never appear in the public API.

-- ── managed_resources ────────────────────────────────────────────────────────
-- One provider-side resource assigned to an organization and mode. The status
-- column is the operation state machine: provisioning and releasing are
-- in-flight states a crash can strand, which is what the reconciler re-drives;
-- active, suspended, and failed are settled; released is terminal.
--
-- Provider-side identifiers and credentials are sensitive: both are stored only
-- as AES-256-GCM ciphertext bound to this org, mode, and row (see
-- secrets.ManagedResourcePurpose), so a leaked dump or a cross-tenant copy
-- yields nothing. attributes holds only non-sensitive, operator-visible facts.
create table managed_resources (
  id              text        primary key check (id ~ '^mr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  resource_type   text        not null check (resource_type in
                    ('email_inbox', 'browser_pool', 'phone_number', 'calling_config', 'sms_sender')),
  provider        text        not null,
  status          text        not null default 'provisioning' check (status in
                    ('provisioning', 'active', 'suspended', 'failed', 'releasing', 'released')),
  idempotency_key text        not null,
  external_ref_ciphertext    bytea,
  credentials_ciphertext     bytea,
  webhook_secret_ciphertext  bytea,
  webhook_configured boolean  not null default false,
  attributes      jsonb       not null default '{}',
  last_error      text        not null default '',
  -- Reconcile lease: op_started_at is stamped when a driver picks the row up,
  -- so the reconciler only reclaims work whose driver has plausibly died.
  op_started_at   timestamptz,
  op_attempts     integer     not null default 0,
  created_at      timestamptz not null default now(),
  updated_at      timestamptz not null default now()
);
-- A replayed provision request (same key) finds its original row instead of
-- creating a second provider-side resource.
create unique index managed_resources_idem_idx on managed_resources (org_id, mode, idempotency_key);
create index managed_resources_list_idx on managed_resources (org_id, mode, created_at desc, id desc);
-- The reconciler's queue: in-flight rows, cheap to scan.
create index managed_resources_inflight_idx on managed_resources (updated_at)
  where status in ('provisioning', 'releasing');

-- ── provider_costs ───────────────────────────────────────────────────────────
-- What a provider charges us for a managed resource, recorded once per stable
-- operation id so a retried provision or metering pass cannot double-count.
-- This is Shadway's cost ledger, distinct from usage_records (what we bill the
-- customer); neither exposes provider details publicly. Append-only.
create table provider_costs (
  operation_id text        primary key,
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  resource_id  text        references managed_resources (id),
  provider     text        not null,
  kind         text        not null,
  amount_micros bigint     not null check (amount_micros >= 0),
  currency     text        not null default 'USD',
  occurred_at  timestamptz not null,
  created_at   timestamptz not null default now()
);
create index provider_costs_org_idx on provider_costs (org_id, mode, occurred_at desc);
create trigger provider_costs_append_only
  before update or delete on provider_costs
  for each row execute function append_only();
