-- Where each revision of an action came from, so the Actions page can say
-- who made or changed it and why. title is what a person calls the action
-- ("Book an interview"); summary says what this revision does or changed;
-- request is what was asked for (a job's task or a person's change); and a
-- revision a job made names its mandate and the job's reason.
alter table capability_revisions
  add column title      text not null default '' check (length(title) <= 120),
  add column summary    text not null default '' check (length(summary) <= 2000),
  add column request    text not null default '' check (length(request) <= 4000),
  add column reason     text not null default '' check (length(reason) <= 2000),
  add column mandate_id text references mandates (id);

-- The library reads each action's runs: how many, how many finished, and the
-- newest.
create index recipe_firings_capability_idx on recipe_firings (capability_id, created_at desc);
