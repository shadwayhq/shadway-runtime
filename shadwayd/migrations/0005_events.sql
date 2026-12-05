-- The public event stream and its delivery.
--
-- The runtime cannot produce the public stream on its own — its ledger is a
-- per-task audit chain, and several public events have no ledger source. So the
-- service owns this outbox: every state change appends an event in the SAME
-- transaction that made the change, so an event is never emitted without its
-- state and state never changes without its event. The SSE endpoint and the
-- webhook worker both read from here.
--
-- Sequence numbers go up within a mandate and never repeat, but gaps are
-- allowed. Consumers order by sequence and use it to spot a missing event; they
-- do not expect an unbroken count. Delivery is at least once and can arrive out
-- of order, so consumers also deduplicate by event id.

-- ── events ───────────────────────────────────────────────────────────────────
-- One public event. Append-only. dedupe_key is the identity of the source change
-- (a ledger operation, a provider event, an approval step); the unique index on
-- it means an at-least-once producer can never append the same event twice.
create table events (
  id          text        primary key check (id ~ '^evt_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id      text        not null references organizations (id),
  mode        text        not null check (mode in ('live', 'test')),
  mandate_id  text        not null references mandates (id),
  sequence    bigint      not null check (sequence >= 1),
  type        text        not null check (type in (
                'mandate.created', 'mandate.status_changed', 'mandate.amended',
                'mandate.approval_requested', 'capability.execution_started',
                'capability.execution_completed', 'capability.execution_failed',
                'approval.resolved', 'external_event.received',
                'commitment.created', 'commitment.updated', 'evidence.created')),
  data        jsonb       not null,
  occurred_at timestamptz not null,
  dedupe_key  text        not null,
  created_at  timestamptz not null default now(),
  unique (mandate_id, sequence),
  unique (mandate_id, dedupe_key)
);
-- Ascending per-mandate reads (the events list and SSE resume).
create index events_mandate_seq_idx on events (mandate_id, sequence);
-- Reverse workspace reads (the account-wide events list).
create index events_workspace_idx on events (org_id, mode, occurred_at desc);
create trigger events_append_only
  before update or delete on events
  for each row execute function append_only();

-- ── mandate_event_seq ────────────────────────────────────────────────────────
-- One row per mandate, holding the next sequence number to hand out. The event
-- producer locks this row (SELECT ... FOR UPDATE), takes next_seq, and bumps it,
-- all inside the same transaction as the event — so numbers within a mandate are
-- handed out one at a time with no duplicates. Locking only this mandate's row
-- means producers for different mandates never block each other.
create table mandate_event_seq (
  mandate_id text   primary key references mandates (id),
  next_seq   bigint not null default 1 check (next_seq >= 1)
);

-- ── webhook_endpoints ────────────────────────────────────────────────────────
-- A customer endpoint that receives signed events. The signing secret is stored
-- encrypted and shown once at creation. During a rotation the previous secret
-- stays valid for a grace window so in-flight deliveries still verify. An
-- endpoint that keeps failing is disabled.
create table webhook_endpoints (
  id                     text        primary key check (id ~ '^whe_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id                 text        not null references organizations (id),
  mode                   text        not null check (mode in ('live', 'test')),
  url                    text        not null,
  -- Event types to send, or the single value '*' for all of them.
  subscribed_events      text[]      not null default '{}',
  status                 text        not null default 'enabled' check (status in ('enabled', 'disabled')),
  secret_ciphertext      bytea       not null,
  prev_secret_ciphertext bytea,
  prev_secret_expires_at timestamptz,
  consecutive_failures   integer     not null default 0 check (consecutive_failures >= 0),
  disabled_at            timestamptz,
  metadata               jsonb       not null default '{}',
  created_at             timestamptz not null default now(),
  updated_at             timestamptz not null default now()
);
create index webhook_endpoints_org_idx on webhook_endpoints (org_id, mode, created_at desc);

-- ── webhook_deliveries ───────────────────────────────────────────────────────
-- One attempt-tracking row per (endpoint, event). The worker claims due rows,
-- sends, and reschedules with backoff until success or exhaustion. Unique on
-- (endpoint, event) so an event is never queued to the same endpoint twice.
create table webhook_deliveries (
  id                   text        primary key check (id ~ '^whd_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id               text        not null references organizations (id),
  mode                 text        not null check (mode in ('live', 'test')),
  endpoint_id          text        not null references webhook_endpoints (id),
  event_id             text        not null references events (id),
  attempt              integer     not null default 0 check (attempt >= 0),
  status               text        not null default 'pending' check (status in ('pending', 'succeeded', 'failed', 'exhausted')),
  next_attempt_at      timestamptz,
  last_response_status integer,
  created_at           timestamptz not null default now(),
  updated_at           timestamptz not null default now(),
  unique (endpoint_id, event_id)
);
-- The worker's queue: due, unsent deliveries.
create index webhook_deliveries_due_idx on webhook_deliveries (status, next_attempt_at);
