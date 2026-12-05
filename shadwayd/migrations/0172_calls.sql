-- Calls people can read: the call record, its transcript and notes, how every
-- call in a workspace works, and what each number shows and does. See
-- docs/CALLS.md.

-- ── phone_calls: the call record ─────────────────────────────────────────────
-- phone_calls stays the one row per call; it gains what a person reads about
-- the call. The id default lets writers that predate this column (a rolling
-- deploy) still produce rows with a public id.
alter table phone_calls
  add column id                 text,
  add column mandate_id         text        references mandates (id),
  add column contact_id         text        references contacts (id),
  add column started_at         timestamptz,
  add column ended_at           timestamptz,
  add column duration_ms        bigint      check (duration_ms is null or duration_ms >= 0),
  add column end_reason         text        not null default '',
  -- Voice-agent authored, so untrusted: shown to people, never planner input
  -- beyond the existing summary fact.
  add column summary            text        not null default '',
  add column voicemail          boolean     not null default false,
  -- unknown until the person answers the recording question; off when the
  -- workspace does not record.
  add column consent            text        not null default 'unknown'
                                  check (consent in ('unknown', 'agreed', 'declined', 'off')),
  add column consent_at_ms      integer     check (consent_at_ms is null or consent_at_ms >= 0),
  add column recording_status   text        not null default 'none'
                                  check (recording_status in ('none', 'pending', 'stored', 'declined', 'withheld', 'deleted', 'failed')),
  -- The vendor's recording URL while the copy is pending; cleared once copied.
  add column recording_source   text        not null default '',
  add column recording_key      text        not null default '',
  add column recording_bytes    bigint      check (recording_bytes is null or recording_bytes >= 0),
  add column recording_attempts integer     not null default 0,
  add column recording_next_at  timestamptz,
  add column taken_over_by      text        references actors (id),
  add column taken_over_at      timestamptz,
  add column ended_by           text        references actors (id),
  -- When the recording and transcript are deleted; set at call end.
  add column retain_until       timestamptz,
  -- The call carried a protected value (a disclosure in its context, or a
  -- private answer delivered mid-call). Its audio and words would hold the
  -- value, so neither is kept: recording_status ends 'withheld' and the
  -- transcript is dropped at call end.
  add column sensitive          boolean     not null default false;

update phone_calls set id = 'call_' || upper(substr(md5(operation_id), 1, 26));
update phone_calls pc set mandate_id = o.mandate_id
  from operations o where o.id = pc.root_operation_id and pc.mandate_id is null;
alter table phone_calls
  alter column id set default ('call_' || upper(substr(md5(random()::text || clock_timestamp()::text), 1, 26))),
  alter column id set not null,
  add constraint phone_calls_id_format check (id ~ '^call_[0-9A-HJKMNP-TV-Z]{20,32}$');
create unique index phone_calls_id_idx on phone_calls (id);

create index phone_calls_mandate_idx on phone_calls (org_id, mode, mandate_id, attempted_at desc)
  where mandate_id is not null;
create index phone_calls_contact_idx on phone_calls (org_id, mode, contact_id, attempted_at desc)
  where contact_id is not null;
create index phone_calls_number_idx on phone_calls (org_id, mode, phone_number_id, attempted_at desc)
  where phone_number_id is not null;
create index phone_calls_list_idx on phone_calls (org_id, mode, attempted_at desc, id desc);
create index phone_calls_recording_due_idx on phone_calls (recording_next_at)
  where recording_status = 'pending';
create index phone_calls_retention_idx on phone_calls (retain_until)
  where retain_until is not null and recording_status <> 'deleted';

-- ── transcripts ──────────────────────────────────────────────────────────────
-- One document per call. The vendor resends the whole transcript on every
-- turn and revises the turn in progress, so the document is replaced, never
-- appended to; version orders replacements for live readers.
create table phone_call_transcripts (
  operation_id text        primary key references phone_calls (operation_id) on delete cascade,
  items        jsonb       not null check (jsonb_typeof(items) = 'array'),
  version      integer     not null default 1 check (version >= 1),
  updated_at   timestamptz not null default now()
);

-- ── notes ────────────────────────────────────────────────────────────────────
-- What a person told Shadway during the call. Kept apart from the transcript so
-- a transcript replace never drops one.
create table phone_call_notes (
  id              text        primary key check (id ~ '^cnote_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  operation_id    text        not null references phone_calls (operation_id) on delete cascade,
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  author_actor_id text        not null references actors (id),
  body            text        not null check (length(body) between 1 and 500),
  at_ms           integer     check (at_ms is null or at_ms >= 0),
  created_at      timestamptz not null default now(),
  delivered_at    timestamptz
);
create index phone_call_notes_call_idx on phone_call_notes (operation_id, created_at);

-- ── how every call works ─────────────────────────────────────────────────────
-- One row per workspace, created on first change; a missing row reads as the
-- defaults below. Hours are minutes from midnight in the callee's time zone;
-- weekdays is a bitmask with bit 0 = Sunday (62 = Monday to Friday).
create table phone_settings (
  org_id         text        not null references organizations (id),
  mode           text        not null check (mode in ('live', 'test')),
  record_calls   boolean     not null default true,
  hours_start    smallint    not null default 480 check (hours_start between 0 and 1439),
  hours_end      smallint    not null default 1200 check (hours_end between 1 and 1440),
  weekdays       smallint    not null default 62 check (weekdays between 1 and 127),
  voice_id       text        not null default '',
  retention_days integer     not null default 90 check (retention_days in (30, 90, 365)),
  updated_at     timestamptz not null default now(),
  updated_by     text        references actors (id),
  primary key (org_id, mode),
  check (hours_end > hours_start)
);

-- ── numbers ──────────────────────────────────────────────────────────────────
alter table phone_numbers
  -- The caller name (CNAM listing): letters, digits and spaces, at most 15.
  add column display_name        text    not null default ''
                                   check (display_name ~ '^[A-Za-z0-9 ]{0,15}$'),
  add column display_name_status text    not null default 'none'
                                   check (display_name_status in ('none', 'pending', 'listed', 'failed')),
  add column is_default          boolean not null default false,
  add column inbound_mode        text    not null default 'answer'
                                   check (inbound_mode in ('answer', 'voicemail')),
  add column greeting            text    not null default '' check (length(greeting) <= 300),
  add column number_type         text    not null default 'local' check (number_type in ('local', 'toll_free')),
  add column locality            text    not null default '',
  add column region              text    not null default '';
create unique index phone_numbers_default_idx on phone_numbers (org_id, mode) where is_default;
