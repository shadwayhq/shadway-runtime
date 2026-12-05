-- Customer credentials are encrypted with tenant/vendor authenticated context.
-- A revoked row remains selected and blocks inference until explicitly rotated.
create table model_connections (
 id text primary key,
 org_id text not null references organizations(id),
 vendor text not null check (vendor in ('anthropic','openrouter','dashscope')),
 encrypted_key bytea,
 version bigint not null default 1 check (version > 0),
 status text not null default 'active' check (status in ('active','revoked')),
 created_at timestamptz not null default now(),
 updated_at timestamptz not null default now(),
 unique(org_id,vendor),
 check ((status='active' and octet_length(encrypted_key)>28) or (status='revoked' and encrypted_key is null))
);
