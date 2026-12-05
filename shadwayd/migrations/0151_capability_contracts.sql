-- An action's two versions.
--
-- The contract is what an action promises a job: its inputs and results,
-- preconditions, the effects derived from its steps, and its guarantees
-- (including every fixed value its writes put in a record). The
-- implementation is how it keeps the promise: the graph, the apps, mappings,
-- the repeat strategy and Verify procedure, and its name and description.
--
-- A job keeps the contract version it started with for its whole life and
-- takes each new implementation of that contract as it is published. So a
-- revision records both numbers. A publish whose contract matches an earlier
-- revision's (contract_hash) is a new implementation of that contract; one
-- with a new contract starts a new contract version at implementation 1.
--
-- Built-in capabilities and revisions published before this change have no
-- contract; the columns stay null for them.
alter table capability_revisions
  add column contract_version       integer check (contract_version >= 1),
  add column implementation_version integer check (implementation_version >= 1),
  add column contract_hash          text,
  add column contract               jsonb,
  add column apps                   text[] not null default '{}';

create unique index capability_revisions_versions_idx
  on capability_revisions (capability_id, contract_version, implementation_version)
  where contract_version is not null;
