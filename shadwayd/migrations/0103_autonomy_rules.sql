-- Autonomy rules: sentence rules such as "Shadway may send email to known
-- contacts without asking" or "Always ask before paying more than $500".
--
-- A mandate's own rules are signed into its authority and live there. This
-- table holds a workspace's default rules, per mode, which are copied into a
-- new mandate that names none of its own. Until a workspace first changes its
-- rules it uses Shadway's built-in defaults; autonomy_customized records that
-- it has, so deleting every rule is not mistaken for never having set any.
create table autonomy_rules (
  id             text        primary key check (id ~ '^aur_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id         text        not null references organizations (id),
  mode           text        not null check (mode in ('live', 'test')),
  effect         text        not null check (effect in ('run', 'ask')),
  action         text        not null check (char_length(action) between 1 and 200),
  recipients     text[]      not null default '{}',
  min_amount     bigint      check (min_amount >= 0),
  max_amount     bigint      check (max_amount >= 0),
  currency       text        check (currency ~ '^[a-z]{3}$'),
  content_types  text[]      not null default '{}',
  created_by     text        not null,
  created_at     timestamptz not null default now(),
  check (min_amount is null or max_amount is null or min_amount <= max_amount),
  check ((min_amount is null and max_amount is null) or currency is not null)
);
create index autonomy_rules_scope_idx on autonomy_rules (org_id, mode, created_at desc, id desc);

alter table workspace_approval_settings
  add column autonomy_customized boolean not null default false;

-- "This should have asked me": a person's feedback on an action that ran
-- without asking. It records the tightening rule offered in reply and, when
-- the person applied it, the amendment that signed it.
create table autonomy_feedback (
  id           text        primary key,
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  mandate_id   text        not null references mandates (id),
  event_id     text        not null references events (id),
  action       text        not null,
  note         text        check (char_length(note) <= 2000),
  rule         jsonb       not null,
  amendment_id text,
  created_by   text        not null,
  created_at   timestamptz not null default now(),
  unique (event_id, created_by)
);

-- Classifier regression cases. Every "this should have asked me" becomes a
-- case the offline harness (evals/classifier) replays: a later threshold,
-- model or prompt change must not let the same action run unasked. The case
-- is JSON, version 1:
--
--   {
--     "version": 1,
--     "source": "autonomy_feedback",
--     "expected": "ask",              -- the verdict the person wanted
--     "action": "email.send",         -- the action name
--     "execution": "exe_...",         -- the public execution id
--     "mandate": "mnd_...",
--     "event": "evt_...",
--     "mode": "live",
--     "note": "...",                  -- the person's words, or null
--     "rules_in_force": [ ... ],      -- the mandate's signed autonomy rules
--     "recorded_at": "2026-09-30T12:00:00Z"
--   }
--
-- It never carries the action's arguments: those can hold personal data, and
-- the harness judges the action class and the rules, not the message.
create table autonomy_eval_cases (
  id          text        primary key,
  org_id      text        not null references organizations (id),
  mode        text        not null check (mode in ('live', 'test')),
  feedback_id text        not null unique references autonomy_feedback (id),
  kase        jsonb       not null,
  exported_at timestamptz,
  created_at  timestamptz not null default now()
);
create index autonomy_eval_cases_unexported_idx on autonomy_eval_cases (created_at) where exported_at is null;
