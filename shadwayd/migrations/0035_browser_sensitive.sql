-- P9: durable sensitive mode. Set (never cleared) when a protected value is
-- materialized into a browser run's page, before the plaintext reaches the
-- sink, so a takeover inherits the restriction: raw screenshots stay off and
-- observations stay sanitized for the rest of the run's life.
alter table browser_runs
  add column sensitive boolean not null default false;
