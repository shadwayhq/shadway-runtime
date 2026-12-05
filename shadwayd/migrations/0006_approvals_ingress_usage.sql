-- The rest of the runtime-facing schema: human approvals, inbound external
-- events, the records providers keep, the durable intents that make external
-- effects safe to retry, and billing-grade usage.

-- ── approvals ────────────────────────────────────────────────────────────────
-- A decision a human owes the mandate. When the mandate hits an authority
-- boundary it pauses and records the request here; an answer resumes the exact
-- waiting run on its topic. action is the redacted, secret-free proposed action.
-- The row never stores the human's secret input (see approval_inputs).
create table approvals (
  id           text        primary key check (id ~ '^apr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  mandate_id   text        not null references mandates (id),
  status       text        not null default 'pending'
                 check (status in ('pending', 'approved', 'rejected', 'expired', 'canceled')),
  question     text        not null check (length(question) between 1 and 2000),
  action       jsonb       not null,
  workflow_id  text        not null,
  resume_topic text        not null,
  requested_at timestamptz not null default now(),
  expires_at   timestamptz not null,
  decision     jsonb,
  metadata     jsonb       not null default '{}',
  updated_at   timestamptz not null default now()
);
create index approvals_list_idx on approvals (org_id, mode, requested_at desc);
create index approvals_mandate_idx on approvals (mandate_id, status);
-- One live request per topic: a duplicate notification cannot open a second.
create unique index approvals_one_pending_per_topic on approvals (resume_topic) where status = 'pending';

-- ── approval_inputs ──────────────────────────────────────────────────────────
-- The human's secret answer (a one-time code, a password), encrypted and
-- short-lived. It is forwarded to the waiting run and deleted on read, so it is
-- never persisted beyond use — the honest form of the contract's promise that
-- these inputs are not stored.
create table approval_inputs (
  approval_id text        primary key references approvals (id),
  ciphertext  bytea       not null,
  expires_at  timestamptz not null
);

-- ── ingress_dedupe ───────────────────────────────────────────────────────────
-- Makes inbound webhook delivery exactly-once. A provider event is claimed under
-- a short lease before it is processed; a redelivery finds it already claimed or
-- completed. Leases expire so a crash mid-processing does not wedge the event.
create table ingress_dedupe (
  provider          text        not null,
  provider_event_id text        not null,
  lease_token       text,
  lease_expires_at  timestamptz,
  completed_at      timestamptz,
  primary key (provider, provider_event_id)
);

-- ── external_events ──────────────────────────────────────────────────────────
-- The normalized record of an inbound occurrence (a reply arrived, a call
-- ended). task_id is null when nothing claimed it (an orphan is recorded, not
-- dropped). Unique per (provider, provider_event_id) so a redelivery records
-- once.
create table external_events (
  id                text        primary key check (id ~ '^ext_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id            text        not null references organizations (id),
  mode              text        not null check (mode in ('live', 'test')),
  provider          text        not null,
  provider_event_id text        not null,
  capability        text        not null,
  kind              text        not null,
  task_id           text        references tasks (task_id),
  correlation_key   text        not null default '',
  payload           jsonb       not null default '{}',
  proof             text        not null default '',
  received_at       timestamptz not null,
  created_at        timestamptz not null default now(),
  unique (provider, provider_event_id)
);

-- ── capability_correlations ──────────────────────────────────────────────────
-- How an inbound event finds its task. When a mandate starts an outbound
-- interaction (sends an email in a thread), it writes the link here; ingress
-- looks a task up by (capability, correlation key).
create table capability_correlations (
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  capability      text        not null,
  correlation_key text        not null,
  task_id         text        not null references tasks (task_id),
  created_at      timestamptz not null default now(),
  primary key (org_id, mode, capability, correlation_key)
);

-- ── provider_credentials ─────────────────────────────────────────────────────
-- Per-org provider configuration (e.g. a connected mailbox), stored encrypted.
-- ref is the opaque handle a mandate's grant carries; the secret is resolved
-- just in time at execution and never reaches the model.
create table provider_credentials (
  id         text        primary key check (id ~ '^prc_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id     text        not null references organizations (id),
  mode       text        not null check (mode in ('live', 'test')),
  provider   text        not null,
  ref        text        not null,
  ciphertext bytea       not null,
  metadata   jsonb       not null default '{}',
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now(),
  unique (org_id, mode, provider, ref)
);

-- ── email_connections ────────────────────────────────────────────────────────
-- The email provider's connect lifecycle: a mailbox a user has linked (or is
-- linking) that the provider can send and receive on.
create table email_connections (
  id            text        primary key check (id ~ '^emc_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id        text        not null references organizations (id),
  mode          text        not null check (mode in ('live', 'test')),
  toolkit       text        not null,
  user_id       text        not null,
  connection_id text        not null default '',
  status        text        not null default 'pending',
  created_at    timestamptz not null default now(),
  updated_at    timestamptz not null default now()
);

-- ── email_sends ──────────────────────────────────────────────────────────────
-- The email provider's store, backing its two-phase send. Because the backend
-- has no idempotency keys, a send is claimed here before dispatch and promoted
-- after; recovery probes the sent folder rather than sending again. Keyed by the
-- send's idempotency key. thread_id doubles as the ingress correlation source.
create table email_sends (
  idempotency_key text        primary key,
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  task_id         text,
  ref             text        not null default '',
  action          text        not null default '',
  status          text        not null default 'attempting' check (status in ('attempting', 'sent', 'rejected')),
  error_code      text        not null default '',
  message_id      text        not null default '',
  thread_id       text        not null default '',
  recipients      text[]      not null default '{}',
  subject         text        not null default '',
  attempted_at    timestamptz not null default now()
);
create index email_sends_thread_idx on email_sends (org_id, mode, thread_id) where thread_id <> '';

-- ── effect_intents ───────────────────────────────────────────────────────────
-- The general form of "claim before you act", so an external effect is safe to
-- retry. An intent is claimed before a consequential call, marked executed after
-- dispatch, and resolved once the outcome is known. The reconcile worker's queue
-- is the intents left claimed-but-unresolved after a crash. Keyed by the stable
-- per-action operation id, so a replay reuses the same intent instead of making
-- a second effect.
create table effect_intents (
  operation_id text        primary key,
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  task_id      text        references tasks (task_id),
  capability   text        not null,
  action       text        not null,
  state        text        not null default 'claimed' check (state in ('claimed', 'executed', 'resolved', 'abandoned')),
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);
create index effect_intents_unresolved_idx on effect_intents (state) where state in ('claimed', 'executed');

-- ── usage_records ────────────────────────────────────────────────────────────
-- Billing-grade consumption, written in the same transaction as the effect and
-- keyed by the same operation id, so a replay records usage once. This is NOT
-- derived from the event stream after the fact — events are a product stream,
-- not an invoice. Append-only.
create table usage_records (
  operation_id text        primary key,
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  mandate_id   text        not null references mandates (id),
  capability   text        not null,
  action_class text        not null,
  units        bigint      not null default 1 check (units >= 0),
  at           timestamptz not null,
  created_at   timestamptz not null default now()
);
create index usage_records_billing_idx on usage_records (org_id, mode, at);
create trigger usage_records_append_only
  before update or delete on usage_records
  for each row execute function append_only();
