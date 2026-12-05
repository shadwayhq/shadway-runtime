-- Legacy recorders use an operation ID and recompute their clock on replay.
-- Preserve their first occurrence time; do not relabel historical consumption.
-- Explicit new measurement/component identities validate timestamps strictly.
create or replace function validate_usage_replay() returns trigger language plpgsql as $$
declare previous usage_records;
begin
  perform pg_advisory_xact_lock(hashtextextended('usage:' || new.operation_id, 0));
  select * into previous from usage_records where operation_id = new.operation_id;
  if found then
    if previous.source_operation_id = '' and new.source_operation_id = '' then
      new.at := previous.at;
    end if;
    if (to_jsonb(previous) - 'created_at') is distinct from (to_jsonb(new) - 'created_at') then
      raise exception 'usage reconciliation conflict: %', new.operation_id using errcode = '23505';
    end if;
  end if;
  return new;
end $$;

create or replace function validate_cost_replay() returns trigger language plpgsql as $$
declare previous provider_costs;
begin
  perform pg_advisory_xact_lock(hashtextextended('cost:' || new.operation_id, 0));
  select * into previous from provider_costs where operation_id = new.operation_id;
  if found then
    if previous.source_operation_id = '' and new.source_operation_id = '' then
      new.occurred_at := previous.occurred_at;
    end if;
    if (to_jsonb(previous) - 'created_at') is distinct from (to_jsonb(new) - 'created_at') then
      raise exception 'provider cost reconciliation conflict: %', new.operation_id using errcode = '23505';
    end if;
  end if;
  return new;
end $$;
