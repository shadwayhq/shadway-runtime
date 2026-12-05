-- A website visit people can follow and replay. The run row already holds the
-- session; these add what a person watching needs: which vendor session is
-- current, the steps in plain words, and the frames Shadway keeps itself
-- (vendor recordings expire after days, job history lasts the plan's term).

-- session_count advances whenever the run moves to a new vendor session (a
-- resume after a wait, or a rollover before the vendor's time limit), so a
-- viewer knows its stream ended and a new one began without guessing.
-- masked records that the page was drawn with private values hidden, which
-- only the element-ref driver does; a run without it keeps the old rule that
-- a protected value turns the view off. page_title is the page's own title,
-- untrusted web text like current_url.
alter table browser_runs
  add column session_count int     not null default 0,
  add column masked        boolean not null default false,
  add column page_title    text    not null default '';

-- One row per step a person would name ("Filled in Jun's name, email and
-- phone"), not per click: consecutive acts the model describes the same way
-- share a step. text is model-written and shown as plain text only.
create table browser_visit_steps (
  id          text        primary key check (id ~ '^bvs_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  run_id      text        not null references browser_runs (id),
  org_id      text        not null references organizations (id),
  mode        text        not null check (mode in ('live', 'test')),
  seq         int         not null,
  text        text        not null,
  url         text        not null default '',
  state       text        not null default 'working' check (state in ('working', 'done', 'failed', 'waiting')),
  acts        int         not null default 0,
  started_at  timestamptz not null default now(),
  ended_at    timestamptz,
  unique (run_id, seq)
);

-- One row per stored frame: a masked screenshot in object storage, taken after
-- a step changed the page. object_key is internal; the API hands out short
-- signed links, never the bucket path.
create table browser_frames (
  id          text        primary key check (id ~ '^bfr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  run_id      text        not null references browser_runs (id),
  org_id      text        not null references organizations (id),
  mode        text        not null check (mode in ('live', 'test')),
  seq         int         not null,
  step_seq    int         not null default 0,
  url         text        not null default '',
  title       text        not null default '',
  object_key  text        not null,
  width       int         not null,
  height      int         not null,
  bytes       int         not null default 0,
  taken_at    timestamptz not null default now(),
  unique (run_id, seq)
);
-- Retention deletes a workspace's oldest frames first.
create index browser_frames_retention_idx on browser_frames (org_id, mode, taken_at);

-- browser_run_changed carries "org_id|mode|run_id" whenever anything a run's
-- stream shows changes, so open streams re-read at once (see 0091).
create function browser_run_changed_notify() returns trigger as $$
begin
  perform pg_notify('browser_run_changed', new.org_id || '|' || new.mode || '|' || new.run_id);
  return null;
end;
$$ language plpgsql;

create function browser_run_row_changed_notify() returns trigger as $$
begin
  if (new.status, new.current_url, new.page_title, new.provider_session_id, new.session_count,
      new.steps_taken, new.result_summary, new.error_code, new.finished_at, new.sensitive)
     is distinct from
     (old.status, old.current_url, old.page_title, old.provider_session_id, old.session_count,
      old.steps_taken, old.result_summary, old.error_code, old.finished_at, old.sensitive) then
    perform pg_notify('browser_run_changed', new.org_id || '|' || new.mode || '|' || new.id);
  end if;
  return null;
end;
$$ language plpgsql;

create trigger browser_runs_changed_notify
  after update on browser_runs
  for each row execute function browser_run_row_changed_notify();

create trigger browser_visit_steps_changed_notify
  after insert or update on browser_visit_steps
  for each row execute function browser_run_changed_notify();

create trigger browser_frames_changed_notify
  after insert on browser_frames
  for each row execute function browser_run_changed_notify();
