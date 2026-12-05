-- Activation dispatch and contract receipts cannot be erased by lease recovery.
create function protect_paid_activation_evidence() returns trigger language plpgsql as $$
begin
 if old.kind='paid_activation' then
  if old.result->>'dispatched'='true' and new.result->>'dispatched' is distinct from 'true' then
   raise exception 'paid activation dispatch is immutable';
  end if;
  if old.result->'contract' is not null and old.result->'contract'<>'null'::jsonb
   and new.result->'contract' is distinct from old.result->'contract' then
   raise exception 'paid activation contract receipt is immutable';
  end if;
 end if;
 return new;
end;
$$;
create trigger paid_activation_evidence_immutable before update on billing_commands
 for each row execute function protect_paid_activation_evidence();
