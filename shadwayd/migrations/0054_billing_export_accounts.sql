-- Customer mappings are not a local commercial ledger. Export is opt-in and
-- its start instant prevents historical activity from becoming newly billable.
create table billing_accounts (
 org_id text primary key references organizations(id),
 metronome_customer_id text not null unique check (length(metronome_customer_id) between 1 and 1024),
 stripe_customer_id text unique,
 contract_id text,
 collection_mode text not null default 'shadow' check (collection_mode in ('shadow', 'prepaid', 'postpaid')),
 collection_enabled boolean not null default false,
 export_enabled boolean not null default false,
 usage_started_at timestamptz not null default now(),
 paid_through timestamptz,
 created_at timestamptz not null default now()
);

alter table billing_outbox add column prepared_payload jsonb;

create function protect_billing_export_payload() returns trigger language plpgsql as $$
begin
 if old.prepared_payload is not null and new.prepared_payload is distinct from old.prepared_payload then
  raise exception 'billing export payload is immutable';
 end if;
 return new;
end;
$$;
create trigger billing_export_payload_immutable before update on billing_outbox
 for each row execute function protect_billing_export_payload();
