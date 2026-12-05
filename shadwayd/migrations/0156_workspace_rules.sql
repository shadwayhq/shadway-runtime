-- Workspace rules: the moments Shadway stops and asks someone, or never does
-- something. The guard reads them on every change, so a rule applies to jobs
-- already running. Each row holds the rule's fields as the rules package
-- validates them; the runtime decides them, so nothing here interprets text.
create table workspace_rules (
  id         text        primary key check (id ~ '^rul_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id     text        not null references organizations (id),
  mode       text        not null check (mode in ('live', 'test')),
  -- position orders the rules; the first matching ask rule decides.
  position   int         not null,
  rule       jsonb       not null,
  created_by text        not null,
  created_at timestamptz not null default now(),
  updated_by text        not null,
  updated_at timestamptz not null default now()
);
create index workspace_rules_org on workspace_rules (org_id, mode, position);

-- A workspace that has never edited its rules uses the starter rules. Its
-- first edit writes them here as rows, so the edit applies to what it had.
create table workspace_rule_settings (
  org_id     text        not null references organizations (id),
  mode       text        not null check (mode in ('live', 'test')),
  updated_by text        not null,
  updated_at timestamptz not null default now(),
  primary key (org_id, mode)
);

-- Company lists name companies by email domain, such as a workspace's
-- competitors. A rule can match people at a company on a list; Shadway never
-- decides who is on one.
create table company_lists (
  id         text        primary key check (id ~ '^lst_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id     text        not null references organizations (id),
  mode       text        not null check (mode in ('live', 'test')),
  name       text        not null check (char_length(name) between 1 and 100),
  domains    text[]      not null default '{}' check (cardinality(domains) <= 500),
  created_by text        not null,
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now(),
  unique (org_id, mode, name)
);

-- rule_decisions records each time a rule stopped a change, and how the stop
-- ended, for a rule's counts and recent decisions. rule_id has no foreign key:
-- a starter rule has no row until the workspace edits its rules, and a
-- deleted rule's history stays readable.
create table rule_decisions (
  id           text        primary key,
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  rule_id      text        not null,
  task_id      text,
  operation_id text,
  effect_index int,
  need_id      text,
  -- asked: someone was asked; held: the change waited for allowed hours;
  -- refused: a never rule stopped it. An ask then ends approved, declined or
  -- expired, set on the same row.
  outcome      text        not null check (outcome in ('asked', 'held', 'refused')),
  resolution   text        check (resolution in ('approved', 'declined', 'expired')),
  summary      text        not null default '' check (char_length(summary) <= 500),
  -- remember are the addresses an ask was about reaching for the first
  -- time; once someone approves it they are known contacts.
  remember     text[]      not null default '{}',
  decided_by   text,
  created_at   timestamptz not null default now(),
  resolved_at  timestamptz,
  check ((resolution is null) = (resolved_at is null)),
  check (resolution is null or outcome = 'asked')
);
create index rule_decisions_rule on rule_decisions (org_id, mode, rule_id, created_at desc);
create unique index rule_decisions_effect on rule_decisions (operation_id, effect_index) where operation_id is not null and effect_index is not null;
create index rule_decisions_need on rule_decisions (need_id) where need_id is not null;
