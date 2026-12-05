-- The actions a job has found and uses.
--
-- A job no longer gets a fixed list of actions at Start. It searches the
-- workspace's actions while it runs and adds the ones it needs; each added
-- action becomes one of its tools. The job keeps the contract version it
-- added for its whole life and runs the newest implementation of that
-- contract whose apps are within its reach. It moves to a newer contract
-- only by adopting it, which is recorded here.
create table task_actions (
  task_id          text        not null references tasks (task_id),
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  capability_id    text        not null references capabilities (id),
  name             text        not null,
  contract_version integer     not null check (contract_version >= 1),
  added_at         timestamptz not null default now(),
  adopted_at       timestamptz,
  primary key (task_id, capability_id)
);
create unique index task_actions_name_idx on task_actions (task_id, name);
