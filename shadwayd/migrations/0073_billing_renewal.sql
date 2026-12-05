-- Extend immutable dispatch and receipt evidence to renewal commands.
create or replace function protect_paid_activation_evidence() returns trigger language plpgsql as $$
begin
 if old.kind in ('paid_activation','paid_renewal') then
  if old.result->>'dispatched'='true' and new.result->>'dispatched' is distinct from 'true' then
   raise exception 'paid subscription dispatch is immutable';
  end if;
  if old.result->'contract' is not null and old.result->'contract'<>'null'::jsonb
   and new.result->'contract' is distinct from old.result->'contract' then
   raise exception 'paid subscription contract receipt is immutable';
  end if;
 end if;
 return new;
end;
$$;
