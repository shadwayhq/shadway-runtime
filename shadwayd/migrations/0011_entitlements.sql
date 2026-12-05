-- Entitlements: which paid add-ons an organization holds, per mode, and under
-- what quota. An add-on names a capability family (email, phone, sms, browser);
-- the family definitions and plan bundles live in code, not here — the beta
-- administers entitlements manually through operator commands, so the table
-- only needs the granted state.
--
-- One row per (org, mode, addon): a re-grant reactivates the existing row
-- rather than stacking a second entitlement, and suspension/end are status
-- transitions on the same row so history stays attached to it.
create table entitlements (
  id          text        primary key check (id ~ '^ent_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id      text        not null references organizations (id),
  mode        text        not null check (mode in ('live', 'test')),
  addon       text        not null check (addon in ('email', 'phone', 'sms', 'browser')),
  plan        text        not null default '',
  status      text        not null default 'active' check (status in ('active', 'suspended', 'ended')),
  -- Units allowed per UTC calendar month, checked against usage_records.
  -- NULL means unmetered.
  quota_units bigint      check (quota_units >= 0),
  metadata    jsonb       not null default '{}',
  created_at  timestamptz not null default now(),
  updated_at  timestamptz not null default now()
);
create unique index entitlements_scope_idx on entitlements (org_id, mode, addon);
