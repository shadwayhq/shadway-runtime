-- A processed inbox row means its reconciliation command is durable, not that
-- payment or funding was confirmed. Command completion is a separate lifecycle.
alter table billing_webhook_events add column reconciliation_command_id text references billing_commands(id);
alter table billing_webhook_events add constraint billing_webhook_handoff_required
 check (state <> 'processed' or reconciliation_command_id is not null);

create function protect_billing_webhook_handoff() returns trigger language plpgsql as $$
begin
 if old.state = 'processed' and
 (new.state,new.reconciliation_command_id,new.processed_at) is distinct from
 (old.state,old.reconciliation_command_id,old.processed_at) then
  raise exception 'billing webhook handoff is immutable';
 end if;
 return new;
end;
$$;
create trigger billing_webhook_handoff_immutable before update on billing_webhook_events
 for each row execute function protect_billing_webhook_handoff();
