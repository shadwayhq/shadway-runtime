-- Workspace events: the public record of changes that belong to the workspace
-- rather than to one mandate — a capability published or archived, a
-- connection added or broken, an automation turned on, paused, or needing a
-- fix.
--
-- Mandate events keep their own table (events.mandate_id is NOT NULL, and its
-- sequence is per mandate). These have no mandate, so they get a separate,
-- append-only table with a sequence per workspace and mode. The same rules
-- hold: an event is written in the same transaction as the change it records,
-- sequence numbers rise and never repeat but may skip, and dedupe_key makes an
-- at-least-once producer safe.
create table workspace_events (
  id           text        primary key check (id ~ '^wev_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  sequence     bigint      not null check (sequence >= 1),
  type         text        not null check (type ~ '^[a-z][a-z_]*\.[a-z][a-z_]*$'),
  subject_type text        not null check (subject_type in ('capability', 'connection', 'automation')),
  subject_id   text        not null check (length(subject_id) between 1 and 64),
  data         jsonb       not null,
  occurred_at  timestamptz not null,
  dedupe_key   text        not null check (length(dedupe_key) between 1 and 300),
  created_at   timestamptz not null default now(),
  unique (org_id, mode, sequence),
  unique (org_id, mode, dedupe_key)
);
create index workspace_events_subject_idx on workspace_events (org_id, mode, subject_id, sequence desc);
create trigger workspace_events_append_only
  before update or delete on workspace_events
  for each row execute function append_only();

-- The next sequence number per workspace and mode, handed out under a row lock
-- in the producing transaction, exactly like mandate_event_seq.
create table workspace_event_seq (
  org_id   text   not null references organizations (id),
  mode     text   not null check (mode in ('live', 'test')),
  next_seq bigint not null default 1 check (next_seq >= 1),
  primary key (org_id, mode)
);
