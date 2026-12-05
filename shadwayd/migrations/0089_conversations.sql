-- Contacts and conversations: the org's memory of who it talks to outside the
-- workspace, independent of any one job. A text belongs to a conversation
-- (one contact address ↔ one workspace number), never to a job; jobs link to
-- conversations, so one thread can span many jobs over time.

-- ── organization actor ───────────────────────────────────────────────────────
-- Work the runtime starts on the org's behalf (reopening a job, intake for an
-- inbound text) needs an author. One organization actor per tenant scope is
-- that author; nothing minted organization actors before this.
create unique index actors_one_organization on actors (org_id, mode) where type = 'organization';

-- ── contacts ─────────────────────────────────────────────────────────────────
-- A person or business the org exchanges messages with. Created on first
-- contact from an unknown address; people can name and merge them later.
create table contacts (
  id           text        primary key check (id ~ '^ctc_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  display_name text        not null default '',
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);
create index contacts_list_idx on contacts (org_id, mode, created_at desc, id desc);

-- An address a contact reaches the org from. 'claimed' means we only have the
-- sender's word for it: anyone can text from any number, and caller ID is
-- spoofable. 'verified' requires proof through a channel already on file, and
-- is what unlocks requests touching payment, identity, or bank details.
create table contact_identities (
  id                  text        primary key check (id ~ '^cid_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id              text        not null references organizations (id),
  mode                text        not null check (mode in ('live', 'test')),
  contact_id          text        not null references contacts (id),
  kind                text        not null check (kind in ('phone', 'email')),
  -- Canonical form (E.164, lower-cased email), as recipients.CanonicalDestination.
  value               text        not null,
  status              text        not null default 'claimed' check (status in ('claimed', 'verified')),
  verification_source text        check (verification_source in ('recipient_challenge', 'identity_provider', 'operator')),
  verified_at         timestamptz,
  first_seen_at       timestamptz not null,
  created_at          timestamptz not null default now(),
  check ((status = 'verified') = (verified_at is not null and verification_source is not null)),
  unique (org_id, mode, kind, value)
);
create index contact_identities_contact_idx on contact_identities (contact_id);

-- ── conversations ────────────────────────────────────────────────────────────
-- One thread between a contact address and a workspace number. Consent is the
-- carrier-facing opt-out state; it lives here because STOP applies to the
-- pair of numbers, not to the person's other addresses.
create table conversations (
  id                 text        primary key check (id ~ '^cnv_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id             text        not null references organizations (id),
  mode               text        not null check (mode in ('live', 'test')),
  contact_id         text        not null references contacts (id),
  channel            text        not null check (channel in ('sms')),
  phone_number_id    text        not null references phone_numbers (id),
  workspace_address  text        not null,
  contact_address    text        not null,
  consent            text        not null default 'unknown' check (consent in ('unknown', 'opted_in', 'opted_out')),
  consent_changed_at timestamptz,
  last_message_at    timestamptz,
  created_at         timestamptz not null default now(),
  updated_at         timestamptz not null default now(),
  unique (org_id, mode, channel, workspace_address, contact_address)
);
create index conversations_contact_idx on conversations (contact_id, last_message_at desc nulls last);
create index conversations_list_idx on conversations (org_id, mode, last_message_at desc nulls last, id desc);

-- ── conversation_messages ────────────────────────────────────────────────────
-- Every message in a conversation, both directions, with its text: the thread
-- view and the agent's context both need it. Inbound rows double as the
-- routing queue: the webhook commits the row with route_status 'pending' and
-- answers the vendor at once, and the router leases it afterwards, since
-- starting or reopening a job can outlast the vendor's acknowledgement window.
create table conversation_messages (
  id                  text        primary key check (id ~ '^cmsg_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id              text        not null references organizations (id),
  mode                text        not null check (mode in ('live', 'test')),
  conversation_id     text        not null references conversations (id),
  direction           text        not null check (direction in ('inbound', 'outbound')),
  -- The vendor's message id: the dedupe key against webhook redelivery.
  provider_message_id text        not null unique,
  body                text        not null default '',
  -- The protected-data guard matched the text (a card, SSN, or registered
  -- secret). The body is then stored empty: plaintext never reaches a durable
  -- surface or a model, and the thread shows that something was withheld.
  body_withheld       boolean     not null default false,
  -- Attachment metadata; vendor URLs expire, so bytes move to artifacts.
  media               jsonb       not null default '[]',
  parts               integer,
  keyword             text        not null default '' check (keyword in ('', 'stop', 'start', 'help')),
  -- A group MMS: other people are on the thread, so nothing answers it
  -- automatically. Anything sent back would reach all of them.
  group_thread        boolean     not null default false,
  -- The job that sent this message, or the job an inbound message reached.
  mandate_id          text        references mandates (id),
  delivery_status     text,
  occurred_at         timestamptz not null,
  created_at          timestamptz not null default now(),
  -- Inbound routing. Null for outbound rows.
  route_status        text        check (route_status in ('pending', 'routed', 'failed')),
  -- What routing decided: delivered, reopened, standing_order, intake,
  -- notified, consent, or dropped.
  route_disposition   text,
  attempts            integer     not null default 0,
  next_attempt_at     timestamptz,
  lease_token         text,
  lease_expires_at    timestamptz,
  last_error          text,
  routed_at           timestamptz,
  check ((direction = 'inbound') = (route_status is not null))
);
create index conversation_messages_thread_idx on conversation_messages (conversation_id, occurred_at, id);
create index conversation_messages_due_idx on conversation_messages (next_attempt_at)
  where route_status = 'pending';
create index conversation_messages_mandate_idx on conversation_messages (mandate_id) where mandate_id is not null;

-- ── conversation_jobs ────────────────────────────────────────────────────────
-- Which jobs took part in a conversation. Routing reads it to find the job
-- waiting on a contact, or a recent one to reopen; last_active_at is bumped
-- whenever the job sends to or receives from the conversation.
create table conversation_jobs (
  conversation_id text        not null references conversations (id),
  mandate_id      text        not null references mandates (id),
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  role            text        not null check (role in ('participant', 'intake')),
  linked_at       timestamptz not null,
  last_active_at  timestamptz not null,
  primary key (conversation_id, mandate_id)
);
create index conversation_jobs_recent_idx on conversation_jobs (conversation_id, last_active_at desc);
create index conversation_jobs_mandate_idx on conversation_jobs (mandate_id);

-- ── attention_items ──────────────────────────────────────────────────────────
-- Something in the workspace needs a person and no job owns it: today, an
-- inbound text no agent handled. Unlike approvals and needs, an item has no
-- mandate, because the point is that no job took it. One item stays open per
-- conversation; later texts fold into it rather than paging people again.
create table attention_items (
  id              text        primary key check (id ~ '^att_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  kind            text        not null check (kind in ('inbound_message')),
  conversation_id text        not null references conversations (id),
  message_id      text        not null references conversation_messages (id),
  summary         text        not null,
  message_count   integer     not null default 1 check (message_count >= 1),
  status          text        not null default 'open' check (status in ('open', 'resolved')),
  resolved_by     text,
  resolved_at     timestamptz,
  created_at      timestamptz not null default now(),
  updated_at      timestamptz not null default now(),
  check ((status = 'resolved') = (resolved_at is not null))
);
create unique index attention_items_open_conversation on attention_items (conversation_id) where status = 'open';
create index attention_items_list_idx on attention_items (org_id, mode, status, updated_at desc, id desc);

-- A notification now describes either an event or an attention item. Items
-- have no event (events belong to a mandate), so the event reference becomes
-- optional and exactly one of the two must be set.
alter table notification_deliveries alter column event_id drop not null;
alter table notification_deliveries
  add column attention_item_id text references attention_items (id) on delete cascade;
alter table notification_deliveries drop constraint notification_deliveries_kind_check;
alter table notification_deliveries add constraint notification_deliveries_kind_check
  check (kind in ('approval', 'task_finished', 'task_failed', 'inbound_message'));
alter table notification_deliveries add constraint notification_deliveries_subject_check
  check ((event_id is null) <> (attention_item_id is null));
create unique index notification_deliveries_attention_user on notification_deliveries (attention_item_id, user_id)
  where attention_item_id is not null;

-- Jobs the runtime opens (intake for a text, a job an intake hands off to)
-- record their origin in metadata; a retried open looks it up first.
create index mandates_origin_idx on mandates (org_id, mode, (metadata ->> 'shadway_origin'))
  where metadata ? 'shadway_origin';
