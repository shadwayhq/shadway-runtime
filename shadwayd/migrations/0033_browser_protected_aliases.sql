-- P8: snapshot the task-scoped protected aliases a browser.run is allowed to
-- propose disclosing. These are opaque references, never protected values.
alter table browser_runs
  add column protected_aliases jsonb not null default '[]'::jsonb;
