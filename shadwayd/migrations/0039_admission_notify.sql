-- LISTEN/NOTIFY fast signals for admission early-wake and policy invalidation.
--
-- These are an optimization layered on top of the durable authority, never the
-- authority itself: a parked operation carries its own retry_at timeout and the
-- admission_waits row is the record a waker consults, so a lost notification only
-- delays a wake to that timeout. The payloads are pipe-joined scope keys the
-- listener splits; the channel names match storage/listener.go.

-- A freed capacity slot signals the pool that changed, so the waker looks up only
-- the operations parked on that (rule, scope) rather than scanning every waiter.
-- It fires only when in_use falls (a release or a reap), never on an acquire, so an
-- admitting effect does not wake anyone.
create function admission_capacity_changed_notify() returns trigger as $$
begin
  if new.in_use < old.in_use then
    perform pg_notify(
      'admission_capacity_changed',
      new.rule_id || '|' || new.scope_kind || '|' || new.scope_id);
  end if;
  return new;
end;
$$ language plpgsql;

create trigger admission_capacity_changed_trigger
  after update on admission_capacity
  for each row execute function admission_capacity_changed_notify();

-- Advancing an org and mode's current policy revision signals a cache holder to
-- drop just that entry, so an urgent limit change binds without waiting out the
-- cache TTL. It fires on the pointer table, so it catches every publish path,
-- including one applied by ops tooling directly in SQL.
create function admission_policy_changed_notify() returns trigger as $$
begin
  perform pg_notify('admission_policy_changed', new.org_id || '|' || new.mode);
  return new;
end;
$$ language plpgsql;

create trigger admission_policy_changed_trigger
  after insert or update on admission_policy_current
  for each row execute function admission_policy_changed_notify();
