-- A workspace's model policy. No row means the defaults: every catalog model is
-- allowed, agents fall back to the deployment's default model, and Shadway's
-- managed keys may pay for calls. allowed_models is null for "every model"
-- rather than an empty array, so an empty allowlist can never lock a workspace
-- out of inference by accident.
create table model_policies (
 org_id text primary key references organizations(id),
 default_model text,
 allowed_models text[],
 customer_keys_only boolean not null default false,
 updated_by text not null,
 updated_at timestamptz not null default now(),
 check (allowed_models is null or cardinality(allowed_models) between 1 and 100)
);

-- Key health for the Models page. last_used_at is written at most about once a
-- minute per connection, so it is a recency signal, not a call log. last_error
-- is a short human message; a later success leaves it in place and the page
-- compares the two timestamps.
alter table model_connections
 add column last_used_at timestamptz,
 add column last_error_at timestamptz,
 add column last_error text,
 add constraint model_connections_last_error_check check ((last_error is null) = (last_error_at is null));
