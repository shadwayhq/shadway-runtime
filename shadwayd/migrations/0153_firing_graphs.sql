-- A firing may run a graph it carries instead of a published revision.
--
-- A job uses an app's own operations (gmail.send, drive.upload) as tools.
-- Each runs as a one-step action whose graph the runtime generates from the
-- connector's manifest when it is called, so it goes through the same effect
-- ledger, guard, repeat safety and read-back as any action without a
-- capability per tool in every workspace. The firing records the exact
-- graph it ran.
alter table recipe_firings
  alter column capability_id drop not null,
  alter column capability_revision_id drop not null,
  add column graph jsonb,
  add constraint recipe_firings_graph_source check (capability_revision_id is not null or graph is not null);
