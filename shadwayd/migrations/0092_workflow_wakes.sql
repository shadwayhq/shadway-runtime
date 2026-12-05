-- Let an API process that runs no worker still wake a durable run.
--
-- A human decision or a routed webhook must reach the one workflow waiting for
-- it. In a process that hosts the worker that is a direct DBOS send; an API-only
-- process has no DBOS runtime and never connects to the DBOS database. It writes
-- the wake here instead, in the application database it already uses, and a
-- worker delivers it with the same idempotency key, so DBOS still inserts each
-- logical message at most once, first payload wins. A row is deleted only after
-- DBOS accepted the send; a crash between the two re-sends a duplicate DBOS
-- discards.
--
-- The insert trigger NOTIFYs workers so delivery takes milliseconds; a worker's
-- periodic sweep of due rows is the backstop for a lost notification.
create table workflow_wakes (
  id               bigint      generated always as identity primary key,
  workflow_id      text        not null check (length(workflow_id) between 1 and 256),
  topic            text        not null check (length(topic) between 1 and 256),
  -- The DBOS idempotency key. Unique with the target so a retried enqueue of
  -- the same logical wake is one row, like DBOS's own first-payload-wins.
  idempotency_key  text        not null check (length(idempotency_key) between 1 and 512),
  -- The agent.Signal, JSON, exactly as DBOS would serialize it.
  payload          jsonb       not null,
  attempts         integer     not null default 0 check (attempts >= 0),
  next_attempt_at  timestamptz not null default now(),
  last_error       text,
  created_at       timestamptz not null default now(),
  unique (workflow_id, topic, idempotency_key)
);
create index workflow_wakes_due_idx on workflow_wakes (next_attempt_at);

create function workflow_wake_requested_notify() returns trigger as $$
begin
  perform pg_notify('workflow_wake_requested', '');
  return null;
end;
$$ language plpgsql;

create trigger workflow_wakes_requested_notify
  after insert on workflow_wakes
  for each row execute function workflow_wake_requested_notify();
