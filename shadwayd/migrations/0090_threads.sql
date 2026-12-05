-- Threads: a person's chat with Shadway that drafts a job, launches it, and
-- then follows it. Chat used to live in a separate composer service with its
-- own database; it now runs in the runtime, so its state lives here beside the
-- mandates it launches. History starts fresh: nothing is copied from the
-- composer database.

-- ── threads ──────────────────────────────────────────────────────────────────
-- One row per thread, scoped to the person (actor) who started it. The reply in
-- progress is tracked on the row itself (turn_*), not in a table of its own:
-- a reply streams from the process that runs it and is written exactly twice,
-- when it is accepted and when it finishes, so there is nothing per token to
-- store.
create table threads (
  id             text        primary key check (id ~ '^thr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id         text        not null references organizations (id),
  mode           text        not null check (mode in ('live', 'test')),
  owner_actor_id text        not null references actors (id),
  -- The first message's client id. Retrying thread creation with it finds the
  -- same thread instead of starting a second one.
  client_id      text        not null check (length(client_id) between 1 and 128),
  title          text        not null default '',
  state          text        not null default 'drafting'
                             check (state in ('drafting', 'ready', 'launching', 'live')),
  -- revision orders what a person acts on (a stale view cannot start or send
  -- over a newer one); version counts every change, including narration, so a
  -- stream on another instance can notice it with one primary-key read.
  revision       integer     not null default 0 check (revision >= 0),
  version        bigint      not null default 0 check (version >= 0),
  -- draft is the working configuration the model edits, open questions
  -- included; summary is the reviewable card, present once the draft is ready.
  draft          jsonb,
  summary        jsonb,
  -- A change to the running job the model proposed, with the executable body
  -- that confirm runs. The browser only ever names its id.
  pending_command jsonb,
  mandate_id     text        references mandates (id),
  mandate_ids    text[]      not null default '{}',
  -- The ids a Start reserved before creating anything, so a retried Start
  -- converges on the same agent and mandate.
  launch         jsonb,
  -- The reply in progress, or the last one that failed. turn_owner names the
  -- process running it; a running reply whose owner is gone is restarted when
  -- the person resends the message.
  turn_id         text,
  turn_client_id  text,
  turn_started_at timestamptz,
  turn_owner      text,
  turn_error      text,
  -- Narration follows one mandate at a time, up to its event sequence.
  watch_mandate_id        text        references mandates (id),
  narrated_seq            bigint      not null default 0 check (narrated_seq >= 0),
  narrations              integer     not null default 0 check (narrations >= 0),
  narration_claimed_until timestamptz,
  created_at     timestamptz not null default now(),
  updated_at     timestamptz not null default now(),
  unique (org_id, mode, owner_actor_id, client_id),
  check ((turn_id is null) = (turn_client_id is null)),
  check ((turn_id is null) = (turn_started_at is null)),
  check (turn_id is not null or (turn_owner is null and turn_error is null))
);
create index threads_list_idx on threads (org_id, mode, owner_actor_id, updated_at desc, id desc);
create index threads_watch_idx on threads (watch_mandate_id) where watch_mandate_id is not null;

-- ── thread_messages ──────────────────────────────────────────────────────────
-- The transcript, append-only. A person's message keeps the id their client
-- chose, which is what makes a resend a retry rather than a second message.
create table thread_messages (
  thread_id  text        not null references threads (id),
  seq        integer     not null check (seq > 0),
  id         text        not null check (length(id) between 1 and 128),
  role       text        not null check (role in ('user', 'assistant')),
  kind       text        not null check (kind in ('message', 'update')),
  body       text        not null,
  reply_to   text,
  created_at timestamptz not null default now(),
  primary key (thread_id, seq),
  unique (thread_id, id)
);
create index thread_messages_reply_idx on thread_messages (thread_id, reply_to) where reply_to is not null;
create trigger thread_messages_append_only
  before update or delete on thread_messages
  for each row execute function append_only();
