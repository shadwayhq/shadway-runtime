-- A rule Shadway wrote from something a person said in a conversation, and
-- what became of it. Thread messages are append-only, so the card's state
-- (added, not now, asked an admin) lives here, keyed by the reply it hangs
-- on. A request from someone who can't add rules waits here for an admin.
create table rule_proposals (
  id           text        primary key,
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  thread_id    text        not null references threads (id),
  message_id   text        not null,
  proposed_by  text        not null,
  sentence     text        not null check (length(sentence) between 1 and 500),
  -- rule is what saving creates; reading is how it read when proposed (its
  -- sentence parts and what it would have done), kept so a card renders
  -- without replaying the workspace's history on every read.
  rule         jsonb       not null check (jsonb_typeof(rule) = 'object'),
  reading      jsonb       not null check (jsonb_typeof(reading) = 'object'),
  note         text,
  status       text        not null default 'proposed'
                           check (status in ('proposed', 'requested', 'added', 'dismissed')),
  rule_id      text,
  decided_by   text,
  decided_at   timestamptz,
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now(),
  unique (thread_id, message_id),
  check ((status = 'added') = (rule_id is not null))
);
create index rule_proposals_thread_idx on rule_proposals (thread_id);
create index rule_proposals_requested_idx on rule_proposals (org_id, mode, created_at desc, id)
  where status = 'requested';
