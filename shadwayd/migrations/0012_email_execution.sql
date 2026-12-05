-- Email execution: the storage the Resend sending provider, the effect-intent
-- executor, and the webhook ingress edge need to run real email end to end. The
-- sending provider keeps its send record and sealed body here; effect_intents
-- gains a persisted denial code so a refused effect replays deterministically;
-- the ingress tables (external_events, capability_correlations, ingress_dedupe)
-- gain the nullability and lookups the router requires.

-- ── managed_resources: add the email_sender type ─────────────────────────────
-- Two email resource types now exist: email_inbox (a Composio-connected mailbox
-- the mailbox provider reads) and email_sender (a Resend sending identity — a
-- platform-domain or a verified customer domain). Both are provisioned and
-- operated the same way; only the backing provider differs.
alter table managed_resources drop constraint managed_resources_resource_type_check;
alter table managed_resources add constraint managed_resources_resource_type_check
  check (resource_type in
    ('email_inbox', 'email_sender', 'browser_pool', 'phone_number', 'calling_config', 'sms_sender'));

-- ── entitlements: add the mailbox add-on ─────────────────────────────────────
-- The Composio read path is a separately purchasable add-on (mailbox), distinct
-- from the Resend sending add-on (email): a tenant may send without a connected
-- mailbox, or connect a mailbox without buying sending.
alter table entitlements drop constraint entitlements_addon_check;
alter table entitlements add constraint entitlements_addon_check
  check (addon in ('email', 'mailbox', 'phone', 'sms', 'browser'));

-- ── email_messages ───────────────────────────────────────────────────────────
-- The Resend provider's send record AND the sealed body store, in one row per
-- send. Keyed by the loop's stable idempotency key (also forwarded to Resend as
-- its Idempotency-Key header), so a replay finds its record instead of sending
-- again. The complete canonical request is persisted because Resend dedupes only
-- when the replayed payload matches byte for byte; request_hash lets the provider
-- reject a replay whose payload drifted.
--
-- The body is sealed (AES-256-GCM, bound to org/mode/key) — model-authored bytes
-- never rest in plaintext. attributes carried elsewhere are operator-visible;
-- this body is not, so it lives in ciphertext, never in a jsonb column.
--
-- provider_message_id is Resend's id, set on promotion to sent; rfc_message_id is
-- the canonical RFC 5322 Message-ID, filled by enrichment after the send (the
-- POST response carries only Resend's id). Both are indexed only where present:
-- provider_message_id backs the get_delivery ownership check and delivery-event
-- correlation, rfc_message_id backs the cross-provider reply bridge.
create table email_messages (
  idempotency_key    text        primary key,
  org_id             text        not null references organizations (id),
  mode               text        not null check (mode in ('live', 'test')),
  task_id            text        references tasks (task_id),
  ref                text        not null default '',
  action             text        not null default '',
  status             text        not null default 'attempting'
                       check (status in ('attempting', 'sent', 'rejected')),
  error_code         text        not null default '',
  provider_message_id text       not null default '',
  rfc_message_id     text        not null default '',
  from_address       text        not null default '',
  from_name          text        not null default '',
  recipients         text[]      not null default '{}',
  cc                 text[]      not null default '{}',
  bcc                text[]      not null default '{}',
  reply_to           text        not null default '',
  subject            text        not null default '',
  request_hash       text        not null default '',
  body_ciphertext    bytea,
  body_html          boolean     not null default false,
  attempted_at       timestamptz not null default now(),
  updated_at         timestamptz not null default now()
);
create index email_messages_task_idx on email_messages (org_id, mode, task_id);
-- One send owns one Resend id (shared platform account, v1): unique where set.
create unique index email_messages_provider_id_idx on email_messages (provider_message_id)
  where provider_message_id <> '';
create index email_messages_rfc_idx on email_messages (rfc_message_id)
  where rfc_message_id <> '';

-- ── email_domain_claims ──────────────────────────────────────────────────────
-- Shadway's ownership claim on a sending domain, taken BEFORE any Resend call so
-- two orgs cannot both provision the same domain in the shared managed account.
-- The domain is normalized (lowercase, trailing dot stripped, IDNA/punycode)
-- before it is claimed, so the primary key is canonical and case variants map to
-- one claim. One verified domain backs exactly one sender resource in v1, so
-- releasing the resource deletes the domain and this claim together.
create table email_domain_claims (
  domain      text        primary key,
  org_id      text        not null references organizations (id),
  mode        text        not null check (mode in ('live', 'test')),
  resource_id text        not null references managed_resources (id),
  created_at  timestamptz not null default now()
);
create index email_domain_claims_resource_idx on email_domain_claims (resource_id);

-- ── effect_intents: persist the denial code ──────────────────────────────────
-- A pre-effect denial (no entitlement, quota exhausted, no active resource) is
-- recorded as an abandoned intent so its replay returns the same result without
-- re-deciding. The code must survive on the row for that replay to be
-- deterministic.
alter table effect_intents add column error_code text not null default '';

-- ── managed_resources: tenant-scoped mailbox correlation ─────────────────────
-- The mailbox provisioner writes the non-secret Composio connection id (and the
-- connected address, trusted metadata for reply-to injection) into attributes on
-- activation. Ingress resolves an inbound reply to its tenant by that connection
-- id before trusting any forgeable Message-ID, so the lookup is indexed.
create index managed_resources_connection_idx
  on managed_resources ((attributes->>'connection_id'))
  where resource_type = 'email_inbox';

-- ── provider_webhook_endpoints ───────────────────────────────────────────────
-- The one webhook endpoint Shadway registers per provider account. account is
-- 'platform' today (the managed Resend/Composio account); BYO provider keys will
-- add rows keyed by their account. Resend mints the signing secret, so both the
-- provider's external id and the secret are sealed (purpose
-- secrets.ProviderWebhookPurpose). The singleton reconciler upserts this row.
create table provider_webhook_endpoints (
  provider              text        not null,
  account               text        not null,
  url                   text        not null default '',
  external_ref_ciphertext bytea,
  secret_ciphertext     bytea,
  created_at            timestamptz not null default now(),
  updated_at            timestamptz not null default now(),
  primary key (provider, account)
);

-- ── external_events: allow a truly orphaned record ───────────────────────────
-- An inbound occurrence the router cannot place in any tenant is recorded, not
-- dropped — but such a record cannot honestly claim an org or a mode, so both
-- become nullable. A routed event fills them from the correlation it matched.
alter table external_events alter column org_id drop not null;
alter table external_events alter column mode drop not null;

-- ── task_resource_pins ───────────────────────────────────────────────────────
-- The stable capability-to-resource assignment for a task. A task pins the
-- resource its first execution selected so every later wake uses the same sender
-- or mailbox, even as newer resources provision — a naive newest-wins selection
-- would flip a running mandate's identity mid-flight. Reassignment is an explicit
-- operator act, never an implicit re-selection.
create table task_resource_pins (
  task_id     text        not null references tasks (task_id),
  capability  text        not null,
  resource_id text        not null references managed_resources (id),
  created_at  timestamptz not null default now(),
  primary key (task_id, capability)
);
