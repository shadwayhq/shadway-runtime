-- Compiled contexts: what the model was shown on each planning wake.
--
-- Together with the ledger's inference entries (what the model said back) and
-- action entries (what it proposed and what the gateway ruled), this makes
-- every decision reconstructible from the record rather than from a rerun.
-- One row per (task, wake), inserted once by the durable loop's deterministic
-- context id; a replayed step finds its row and moves on. Operator-internal:
-- nothing here is served by the public API or the event stream.
create table compiled_contexts (
  id      text        primary key,
  task_id text        not null references tasks (task_id),
  wake    integer     not null check (wake >= 0),
  trigger jsonb       not null,
  prompt  jsonb       not null,
  at      timestamptz not null,
  unique (task_id, wake)
);
