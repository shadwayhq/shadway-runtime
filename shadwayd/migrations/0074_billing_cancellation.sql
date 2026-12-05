-- Cancellation dispatch and termination evidence survive lease recovery.
create function protect_paid_cancellation_evidence() returns trigger language plpgsql as $$
begin
 if old.kind='paid_cancellation' then
  if old.result->>'dispatched'='true' and new.result->>'dispatched' is distinct from 'true' then
   raise exception 'paid cancellation dispatch is immutable';
  end if;
  if old.result->'ended' is not null and old.result->'ended'<>'null'::jsonb
   and new.result->'ended' is distinct from old.result->'ended' then
   raise exception 'paid cancellation evidence is immutable';
  end if;
 end if;
 return new;
end;
$$;
create trigger paid_cancellation_evidence_immutable before update on billing_commands
 for each row execute function protect_paid_cancellation_evidence();
