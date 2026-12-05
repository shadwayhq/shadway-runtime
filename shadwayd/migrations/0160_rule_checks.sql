-- rule_checks keeps the facts of each change the rules were checked against,
-- so a rule a person is writing can be replayed over recent work ("would
-- have asked 3 times"). Facts are what the rules read (the app, the kinds of
-- change, who it reached, when), never message content.
create table rule_checks (
  id         text        primary key,
  org_id     text        not null references organizations (id),
  mode       text        not null check (mode in ('live', 'test')),
  task_id    text,
  facts      jsonb       not null,
  checked_at timestamptz not null
);
create index rule_checks_recent on rule_checks (org_id, mode, checked_at desc);
