-- Preserve an accepted provider message identity even when the segment count
-- is not yet known. This is evidence for reconciliation, never a charge or a
-- completed send. A later definitive result may coexist with the observation.
alter table sms_send_intents
 add column observation jsonb,
 add column observed_at timestamptz,
 add constraint sms_send_observation_pair check ((observation is null) = (observed_at is null)),
 add constraint sms_send_observation_object check (observation is null or jsonb_typeof(observation) = 'object');

create function protect_sms_send_observation() returns trigger language plpgsql as $$
begin
 if old.observation is not null and new.observation is distinct from old.observation then
  raise exception 'SMS send observation is immutable';
 end if;
 if old.observed_at is not null and new.observed_at is distinct from old.observed_at then
  raise exception 'SMS send observation time is immutable';
 end if;
 return new;
end;
$$;

create trigger sms_send_observation_immutable before update on sms_send_intents
 for each row execute function protect_sms_send_observation();
