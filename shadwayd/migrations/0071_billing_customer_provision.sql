-- Provider dispatch times and recovered identities survive every retry. A
-- crashed worker cannot reset the provider idempotency window or replace a
-- previously verified customer with another account.
create function protect_customer_provision_evidence() returns trigger language plpgsql as $$
begin
 if old.kind='customer_provision' then
  if old.result->>'stripe_dispatched_at' is not null
   and new.result->>'stripe_dispatched_at' is distinct from old.result->>'stripe_dispatched_at' then
   raise exception 'customer dispatch time is immutable';
  end if;
  if old.result->>'stripe_customer_id' is not null
   and new.result->>'stripe_customer_id' is distinct from old.result->>'stripe_customer_id' then
   raise exception 'Stripe customer receipt is immutable';
  end if;
  if old.result->>'metronome_dispatched'='true'
   and new.result->>'metronome_dispatched' is distinct from 'true' then
   raise exception 'Metronome customer dispatch is immutable';
  end if;
 end if;
 return new;
end;
$$;
create trigger customer_provision_evidence_immutable before update on billing_commands
 for each row execute function protect_customer_provision_evidence();
