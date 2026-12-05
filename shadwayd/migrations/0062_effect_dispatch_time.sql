-- Preserve the execution instant across retries of the bookkeeping tail. Do not
-- backfill old activity with migration time: it is not evidence of consumption.
alter table effect_intents add column dispatched_at timestamptz;

create function guard_effect_dispatch_time() returns trigger language plpgsql as $$
begin
  if old.dispatched_at is not null and new.dispatched_at is distinct from old.dispatched_at then
    raise exception 'effect dispatch time is immutable';
  end if;
  return new;
end;
$$;

create trigger effect_dispatch_time_immutable before update on effect_intents
for each row execute function guard_effect_dispatch_time();
