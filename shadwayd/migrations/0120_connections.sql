-- Connections: a workspace's authorized link to a business app (a Microsoft
-- 365 or Google Workspace account today). Credentials are sealed with the
-- tenant, mode and row as authenticated context and are never returned by the
-- API; the executing path opens them only after an Allow verdict.
create table connections (
 id text primary key,
 org_id text not null references organizations(id),
 mode text not null check (mode in ('live','test')),
 connector_id text not null check (connector_id ~ '^[a-z][a-z0-9_]{1,62}$'),
 status text not null check (status in ('pending','active','needs_attention','revoked')),
 auth_kind text not null check (auth_kind in ('oauth2','api_token','basic','broker')),
 display_name text not null default '',
 -- account_label is who the connection acts as (an email address), shown to
 -- people; settings holds non-secret facts such as the Microsoft tenant.
 account_label text,
 settings jsonb not null default '{}'::jsonb,
 granted_scopes text[] not null default '{}',
 encrypted_credentials bytea,
 credential_version bigint not null default 1 check (credential_version > 0),
 credential_expires_at timestamptz,
 broker_account_id text,
 created_by text,
 created_at timestamptz not null default now(),
 updated_at timestamptz not null default now(),
 last_used_at timestamptz,
 last_tested_at timestamptz,
 last_error_at timestamptz,
 last_error text,
 check (status <> 'revoked' or (encrypted_credentials is null and broker_account_id is null)),
 check (encrypted_credentials is null or octet_length(encrypted_credentials) > 28)
);
create index connections_org_mode_created on connections (org_id, mode, created_at, id);

-- One pending authorization per state. The state's nonce is stored hashed so
-- a database read cannot complete someone else's sign-in; the PKCE verifier
-- is sealed. A state is consumed once.
create table connection_oauth_states (
 nonce_hash bytea primary key check (octet_length(nonce_hash) = 32),
 connection_id text not null references connections(id) on delete cascade,
 org_id text not null references organizations(id),
 mode text not null check (mode in ('live','test')),
 step text not null check (step in ('authorize','admin_consent','broker')),
 encrypted_verifier bytea,
 return_url text,
 expires_at timestamptz not null,
 consumed_at timestamptz,
 created_at timestamptz not null default now()
);
create index connection_oauth_states_expiry on connection_oauth_states (expires_at);

-- Workspace demand for apps that are listed as coming soon. One row per
-- person per app; asking again updates the intended use.
create table connector_requests (
 id text primary key,
 org_id text not null references organizations(id),
 connector_id text not null check (connector_id ~ '^[a-z][a-z0-9_]{1,62}$'),
 requested_by text not null,
 intended_use text not null default '' check (length(intended_use) <= 2000),
 created_at timestamptz not null default now(),
 updated_at timestamptz not null default now(),
 unique (org_id, connector_id, requested_by)
);

-- The store-claimed idempotency floor for connector writes: one row per
-- (connection, idempotency key), claimed before dispatch and completed with
-- the outcome. A pending row is an attempt in flight or interrupted.
create table connector_effects (
 connection_id text not null references connections(id) on delete cascade,
 idempotency_key text not null check (length(idempotency_key) between 1 and 255),
 fingerprint bytea not null check (octet_length(fingerprint) = 32),
 state text not null check (state in ('pending','succeeded','failed','released')),
 output jsonb,
 error_code text check (error_code is null or error_code in ('bad_input','not_found','rejected','unavailable','unknown_outcome')),
 error_message text,
 created_at timestamptz not null default now(),
 updated_at timestamptz not null default now(),
 primary key (connection_id, idempotency_key)
);

-- Triggers a connection is watching: the poll cursor, and for pushed
-- triggers the vendor subscription. hook_id is the unguessable path segment
-- deliveries arrive on; the shared secret a vendor echoes is derived from the
-- row id and never stored.
create table connector_watches (
 id text primary key,
 connection_id text not null references connections(id) on delete cascade,
 trigger_key text not null,
 -- params say what is watched (a table, a folder); params_key is their
 -- canonical digest, so one connection can watch several tables.
 params jsonb not null default '{}'::jsonb,
 params_key text not null default '',
 hook_id text not null unique,
 cursor text,
 vendor_subscription_id text,
 vendor_resource_id text,
 vendor_resource text,
 subscription_expires_at timestamptz,
 next_poll_at timestamptz not null default now(),
 last_polled_at timestamptz,
 last_error text,
 status text not null default 'active' check (status in ('active','paused')),
 created_at timestamptz not null default now(),
 updated_at timestamptz not null default now(),
 unique (connection_id, trigger_key, params_key)
);
create index connector_watches_due on connector_watches (next_poll_at) where status = 'active';
create index connector_watches_renewal on connector_watches (subscription_expires_at) where status = 'active' and vendor_subscription_id is not null;

-- Changes a watch observed, deduped per (watch, event key) so a redelivered
-- or re-polled change is recorded once. The automation runtime consumes them.
create table connector_events (
 id text primary key,
 watch_id text not null references connector_watches(id) on delete cascade,
 connection_id text not null references connections(id) on delete cascade,
 org_id text not null references organizations(id),
 mode text not null check (mode in ('live','test')),
 trigger_key text not null,
 event_key text not null,
 item_id text not null default '',
 payload jsonb not null default '{}'::jsonb,
 received_at timestamptz not null default now(),
 consumed_at timestamptz,
 unique (watch_id, event_key)
);
create index connector_events_unconsumed on connector_events (org_id, mode, received_at) where consumed_at is null;
