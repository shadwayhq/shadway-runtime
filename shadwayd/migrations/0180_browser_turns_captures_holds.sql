-- What the browser needs to report reliably and to keep a visit going.

-- browser_turn_failures records every browsing turn whose answer could not be
-- acted on, with what came back: how it stopped and how many tokens it used.
-- A failed answer used to leave no trace but a billing row; this is the record
-- a diagnosis reads. Shape only: never the answer's text.
create table browser_turn_failures (
  run_id           text        not null references browser_runs (id),
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  at               timestamptz not null default now(),
  reason           text        not null,
  stop_reason      text        not null default '',
  tool_calls       int         not null default 0,
  output_tokens    int,
  reasoning_tokens int,
  model            text        not null default '',
  provider         text        not null default ''
);
create index browser_turn_failures_run_idx on browser_turn_failures (run_id, at);

-- browser_captures holds page text the browsing agent saved for its result:
-- the page's own words, read by the runtime, so the agent never retypes a
-- page into its report. Web content, stored as untrusted text.
create table browser_captures (
  id         text        primary key check (id ~ '^bcp_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  run_id     text        not null references browser_runs (id),
  org_id     text        not null references organizations (id),
  mode       text        not null check (mode in ('live', 'test')),
  seq        int         not null,
  label      text        not null default '',
  url        text        not null default '',
  text       text        not null,
  created_at timestamptz not null default now(),
  unique (run_id, seq)
);

-- held_until keeps a finished run's browser open for a short while, so the
-- job's next browser step continues on the same page with the same sign-ins
-- instead of starting over. A later run in the same task takes the session
-- over (clearing this and the old row's session id); otherwise it is
-- released once the hold passes, and the vendor's own timeout backs that up.
alter table browser_runs add column held_until timestamptz;
create index browser_runs_held_idx on browser_runs (task_id, held_until) where held_until is not null;
