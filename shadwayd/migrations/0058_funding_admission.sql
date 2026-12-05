-- Immutable operational rate ceilings, not customer price books.
create table billing_rate_snapshots (
 version text primary key,
 effective_at timestamptz not null,
 effective_until timestamptz,
 service text not null,
 dimensions jsonb not null check (jsonb_typeof(dimensions)='object'),
 unit text not null,
 admission_rate numeric not null check (admission_rate>=0),
 source_metronome_reference text not null check (source_metronome_reference<>''),
 source_configuration_hash text not null check (source_configuration_hash<>''),
 refreshed_at timestamptz not null default now(),
 check (effective_until is null or effective_until>effective_at)
);
create trigger billing_rate_snapshots_append_only before update or delete on billing_rate_snapshots
 for each row execute function append_only();

-- Rebuildable snapshots only: funds, rated views and payment state are owned by
-- their providers. A funding refresh and exposure reconciliation commit together.
create table billing_state_cache (
 org_id text not null references organizations(id),
 cache_key text not null,
 payload jsonb not null,
 provider_reference text not null,
 refreshed_at timestamptz not null default now(),
 primary key (org_id,cache_key)
);

create table usage_reservations (
 id text primary key,
 org_id text not null references organizations(id),
 operation_id text not null,
 service text not null,
 snapshot_version text not null references billing_rate_snapshots(version),
 reserved_quantity bigint not null check (reserved_quantity>=0),
 amount numeric not null check (amount>=0),
 work_until timestamptz not null,
 state text not null default 'active' check (state in ('active','consumed','reconciled','voided')),
 reconciliation_reference text,
 created_at timestamptz not null default now(),
 reconciled_at timestamptz
);
create index usage_reservations_exposure on usage_reservations(org_id) where state in ('active','consumed');
create function protect_usage_reservation() returns trigger language plpgsql as $$
begin
 if tg_op='DELETE' then raise exception 'usage reservation history cannot be deleted'; end if;
 if (new.id,new.org_id,new.operation_id,new.service,new.snapshot_version,new.reserved_quantity,new.amount,new.work_until,new.created_at)
 is distinct from (old.id,old.org_id,old.operation_id,old.service,old.snapshot_version,old.reserved_quantity,old.amount,old.work_until,old.created_at) then
  raise exception 'usage reservation identity is immutable';
 end if;
 if old.state in ('reconciled','voided') and (new.state,new.reconciliation_reference,new.reconciled_at)
 is distinct from (old.state,old.reconciliation_reference,old.reconciled_at) then
  raise exception 'resolved exposure is immutable';
 end if;
 if new.state in ('reconciled','voided') and (new.reconciliation_reference is null or new.reconciliation_reference='') then
  raise exception 'resolving exposure requires reconciliation evidence';
 end if;
 return new;
end;
$$;
create trigger usage_reservations_immutable before update or delete on usage_reservations
 for each row execute function protect_usage_reservation();
