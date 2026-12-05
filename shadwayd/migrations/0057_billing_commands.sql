-- Durable identities for provisioning and financial commands. The external
-- provider owns commercial state; these rows prevent duplicate side effects.
create table billing_commands (
 id text primary key,
 org_id text references organizations(id),
 kind text not null,
 request_hash text not null,
 request jsonb not null,
 state text not null default 'pending' check (state in ('pending','running','succeeded','failed','uncertain','review')),
 result jsonb,
 attempts integer not null default 0,
 lease_token text,
 lease_until timestamptz,
 available_at timestamptz not null default now(),
 created_at timestamptz not null default now(),
 completed_at timestamptz,
 last_error text not null default ''
);
create index billing_commands_pending on billing_commands(available_at) where state='pending';
create function protect_billing_command_identity() returns trigger language plpgsql as $$
begin
 if tg_op='DELETE' then raise exception 'billing commands cannot be deleted'; end if;
 if (new.id,new.org_id,new.kind,new.request_hash,new.request,new.created_at)
 is distinct from (old.id,old.org_id,old.kind,old.request_hash,old.request,old.created_at) then
  raise exception 'billing command identity is immutable';
 end if;
 if old.state='succeeded' and (new.state,new.result,new.completed_at) is distinct from (old.state,old.result,old.completed_at) then
  raise exception 'completed billing command is immutable';
 end if;
 return new;
end;
$$;
create trigger billing_command_identity_immutable before update or delete on billing_commands
 for each row execute function protect_billing_command_identity();
