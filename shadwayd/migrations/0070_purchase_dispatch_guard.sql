-- Dispatch evidence survives every later payment state and reconciliation.
create function protect_purchase_dispatch() returns trigger language plpgsql as $$
begin
 if old.kind='prepaid_purchase' and old.result->>'dispatched'='true'
 and new.result->>'dispatched' is distinct from 'true' then
  raise exception 'purchase dispatch evidence is immutable';
 end if;
 return new;
end;
$$;
create trigger purchase_dispatch_immutable before update on billing_commands
 for each row execute function protect_purchase_dispatch();
