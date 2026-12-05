-- Expand in place: operation_id remains the legacy idempotency key so older
-- workers can coexist. New writers supply a stable measurement key there and
-- retain the actual operation in source_operation_id. No historical export.
alter table usage_records
  add column source_operation_id text not null default '',
  add column schema_version integer not null default 1 check (schema_version > 0),
  add column meter text not null default 'action_count',
  add column unit text not null default 'count',
  add column dimensions jsonb not null default '{}' check (jsonb_typeof(dimensions) = 'object'),
  add column credential_owner text not null default 'shadway' check (credential_owner in ('shadway', 'customer', 'none')),
  add column evidence_ref text not null default '',
  add column interval_start timestamptz,
  add column correction_of text references usage_records(operation_id),
  add constraint usage_interval_valid check (interval_start is null or interval_start <= at);

create table billing_outbox (
  usage_id text primary key references usage_records(operation_id),
  state text not null default 'pending' check (state in ('pending', 'delivered', 'quarantined')),
  attempts integer not null default 0 check (attempts >= 0),
  available_at timestamptz not null default now(),
  lease_token text,
  lease_until timestamptz,
  delivered_at timestamptz,
  last_error text not null default '',
  created_at timestamptz not null default now()
);
create index billing_outbox_pending on billing_outbox(available_at) where state = 'pending';

-- Serialize duplicate identities before ON CONFLICT can silently swallow an
-- inconsistent replay. Financial history remains protected by append_only().
create function validate_usage_replay() returns trigger language plpgsql as $$
declare previous usage_records;
begin
  perform pg_advisory_xact_lock(hashtextextended('usage:' || new.operation_id, 0));
  select * into previous from usage_records where operation_id = new.operation_id;
  if found and (to_jsonb(previous) - 'created_at') is distinct from (to_jsonb(new) - 'created_at') then
    raise exception 'usage reconciliation conflict: %', new.operation_id using errcode = '23505';
  end if;
  return new;
end $$;
create trigger usage_replay_check before insert on usage_records for each row execute function validate_usage_replay();

create function enqueue_usage_export() returns trigger language plpgsql as $$
begin
  if new.mode = 'live' then
    insert into billing_outbox(usage_id) values (new.operation_id);
  end if;
  return new;
end $$;
create trigger usage_export after insert on usage_records for each row execute function enqueue_usage_export();

-- Preserve legacy integer micros for old readers. Exact costs are decimal USD
-- strings at the storage boundary; unknown is distinct from measured zero.
alter table provider_costs
  add column source_operation_id text not null default '',
  add column amount_decimal numeric,
  add column cost_known boolean not null default true,
  add column correction_of text references provider_costs(operation_id),
  add constraint provider_cost_exact_finite check (amount_decimal is null or amount_decimal::text not in ('NaN', 'Infinity', '-Infinity'));

create function validate_cost_replay() returns trigger language plpgsql as $$
declare previous provider_costs;
begin
  perform pg_advisory_xact_lock(hashtextextended('cost:' || new.operation_id, 0));
  select * into previous from provider_costs where operation_id = new.operation_id;
  if found and (to_jsonb(previous) - 'created_at') is distinct from (to_jsonb(new) - 'created_at') then
    raise exception 'provider cost reconciliation conflict: %', new.operation_id using errcode = '23505';
  end if;
  return new;
end $$;
create trigger provider_cost_replay_check before insert on provider_costs for each row execute function validate_cost_replay();
