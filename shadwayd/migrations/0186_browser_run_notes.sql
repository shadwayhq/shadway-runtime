-- A note a person sends Shadway while watching a website visit ("use Jun as
-- his preferred name everywhere"). The browsing model reads every note on the
-- run before each step, from its next step on; delivered_at records the first
-- step that carried it, so the person sees it was read.
create table browser_run_notes (
  id              text        primary key check (id ~ '^bnote_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  run_id          text        not null references browser_runs (id),
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  author_actor_id text        not null references actors (id),
  body            text        not null check (length(body) between 1 and 500),
  created_at      timestamptz not null default now(),
  delivered_at    timestamptz
);
create index browser_run_notes_run_idx on browser_run_notes (run_id, created_at);

-- Open streams re-read when a note arrives or is read (see 0179).
create trigger browser_run_notes_changed_notify
  after insert or update on browser_run_notes
  for each row execute function browser_run_changed_notify();
