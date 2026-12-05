-- Wake the operation runners the moment there is work, instead of at their next
-- sweep (docs/PERFORMANCE.md, "Split API and worker").
--
-- A loop operation used to wait for the runner's 5-second tick twice: once to be
-- leased after it was placed, and once more for its parent wake to be delivered
-- after it settled. On prod that was a median of 3.3 s to start a browser run and
-- 1.9 s to hand its result back. The triggers below notify the workers on commit,
-- from whichever process wrote the row, so the API process placing an operation
-- and the worker driving it need no other link. The sweeps stay as the backstop:
-- a notification lost while a listener reconnects only costs the old latency.

-- A loop operation is leasable when it is queued or running with no live lease.
-- Row-level so the condition can look at the row; Postgres folds identical
-- payloads sent in one transaction into one notification.
create function operation_leasable_notify() returns trigger as $$
begin
  perform pg_notify('operation_kick', 'sweep');
  return null;
end;
$$ language plpgsql;

create trigger operation_leasable_notify
  after insert or update of status, lease_expires_at on operations
  for each row
  when (new.run_mode = 'loop'
    and new.status in ('queued', 'running')
    and new.lease_expires_at is null)
  execute function operation_leasable_notify();

-- An event the parent must see (a settle, a park, a need) is ready to route.
create function operation_parent_wake_notify() returns trigger as $$
begin
  perform pg_notify('operation_kick', 'wakes');
  return null;
end;
$$ language plpgsql;

create trigger operation_parent_wake_notify
  after insert on operation_events
  for each row
  when (new.parent_wake)
  execute function operation_parent_wake_notify();
