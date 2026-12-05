-- The application version that takes new work.
--
-- A deploy leaves the old revision's instance running while connections it
-- holds drain, and its background loops kept leasing new operations and
-- starting jobs: a prod follow-up ran on code a deploy had already replaced.
-- The deploy writes the version it rolled out here once traffic has moved, and
-- an instance running any other version finishes what it holds and takes
-- nothing new. A no-traffic candidate, and one whose rollout failed, never
-- matches, so it never takes work either. No row means no deploy has named a
-- version (local development): every instance takes work.
create table active_app_version (
  id           smallint    primary key default 1 check (id = 1),
  app_version  text        not null check (app_version <> ''),
  activated_at timestamptz not null default now()
);
