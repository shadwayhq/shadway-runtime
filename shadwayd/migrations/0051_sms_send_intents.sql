-- An uncertain dispatch is never automatically eligible to send again.
-- This operational intent stores a request digest, not message plaintext.
create table sms_send_intents (
 idempotency_key text primary key,
 org_id text not null references organizations(id),
 mode text not null check (mode in ('live', 'test')),
 request_hash bytea not null check (octet_length(request_hash) = 32),
 result jsonb,
 attempted_at timestamptz not null default now(),
 completed_at timestamptz,
 check ((result is null) = (completed_at is null))
);
