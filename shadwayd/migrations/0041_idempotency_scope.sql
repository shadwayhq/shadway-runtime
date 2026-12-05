-- An idempotency key belongs to one environment and one API contract version.
-- Without both dimensions a test request can consume/replay a live key, and a
-- request made under a newer contract can receive an older response shape.
alter table idempotency_keys add column mode text;
alter table idempotency_keys add column api_version text;

update idempotency_keys i
set mode = l.mode
from request_log l
where l.id = i.request_id and l.org_id = i.org_id and l.mode is not null;

-- Locks with no request-log evidence cannot be scoped safely. They are either
-- abandoned in-flight rows or predate request logging; dropping them permits a
-- retry instead of risking a cross-environment replay.
delete from idempotency_keys where mode is null;

update idempotency_keys i
set api_version = o.default_api_version
from organizations o
where o.id = i.org_id;

alter table idempotency_keys alter column mode set not null;
alter table idempotency_keys
  add constraint idempotency_keys_mode_check check (mode in ('live', 'test'));
alter table idempotency_keys alter column api_version set not null;
alter table idempotency_keys drop constraint idempotency_keys_pkey;
alter table idempotency_keys
  add primary key (org_id, mode, api_version, idempotency_key);
