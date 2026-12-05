-- Verified financial notifications are retained independently of operational
-- history. They are hints for provider-state reconciliation, not balance grants.
create table billing_webhook_events (
 provider text not null check (provider in ('stripe','metronome')),
 event_id text not null,
 event_type text not null,
 body_hash text not null,
 body_cipher bytea not null,
 received_at timestamptz not null default now(),
 signed_at timestamptz not null,
 state text not null default 'pending' check (state in ('pending','processed','exception')),
 attempts integer not null default 0,
 available_at timestamptz not null default now(),
 lease_token text,
 lease_until timestamptz,
 last_error text not null default '',
 processed_at timestamptz,
 primary key (provider,event_id)
);
create index billing_webhook_pending on billing_webhook_events (available_at) where state='pending';

create function protect_billing_webhook_evidence() returns trigger language plpgsql as $$
begin
 if tg_op = 'DELETE' then raise exception 'billing webhook evidence cannot be deleted'; end if;
 if (new.provider,new.event_id,new.event_type,new.body_hash,new.body_cipher,new.received_at,new.signed_at)
 is distinct from (old.provider,old.event_id,old.event_type,old.body_hash,old.body_cipher,old.received_at,old.signed_at) then
  raise exception 'billing webhook evidence is immutable';
 end if;
 return new;
end;
$$;
create trigger billing_webhook_evidence_immutable before update or delete on billing_webhook_events
 for each row execute function protect_billing_webhook_evidence();
