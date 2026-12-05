-- Operational receipts prevent a metered read from issuing another paid request
-- on workflow replay. A claimed request with no receipt remains uncertain.
alter table effect_intents
 add column provider_request_hash bytea check (provider_request_hash is null or octet_length(provider_request_hash)=32),
 add column provider_result_cipher bytea;

create function guard_effect_provider_request() returns trigger language plpgsql as $$
begin
 if old.provider_request_hash is not null and new.provider_request_hash is distinct from old.provider_request_hash then
  raise exception 'provider request identity is immutable';
 end if;
 if old.provider_result_cipher is not null and new.provider_result_cipher is not null and new.provider_result_cipher is distinct from old.provider_result_cipher then
  raise exception 'provider receipt cannot be replaced';
 end if;
 return new;
end;
$$;
create trigger effect_provider_request_immutable before update on effect_intents
for each row execute function guard_effect_provider_request();
