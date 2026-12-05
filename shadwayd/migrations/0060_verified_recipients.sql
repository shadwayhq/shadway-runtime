-- Ownership challenges are organization scoped. Retain revoked rows so a
-- destination cannot reset delivery limits by being removed and re-added.
create table verified_recipients (
 id text primary key,
 org_id text not null references organizations(id),
 kind text not null check (kind in ('email','phone')),
 destination text not null,
 status text not null check (status in ('pending','verified','revoked')),
 challenge_id text not null,
 proof_hash bytea not null check (octet_length(proof_hash)=32),
 challenge_expires_at timestamptz not null,
 attempts integer not null default 0 check (attempts between 0 and 5),
 delivery_day timestamptz not null,
 deliveries integer not null check (deliveries between 1 and 3),
 verified_at timestamptz,
 revoked_at timestamptz,
 created_at timestamptz not null default now(),
 unique(org_id,kind,destination),
 unique(org_id,challenge_id)
);
create index verified_recipients_org on verified_recipients(org_id);
create function retain_recipient_identity() returns trigger language plpgsql as $$
begin
 if tg_op='DELETE' then raise exception 'recipient verification history cannot be deleted'; end if;
 if (new.id,new.org_id,new.kind,new.destination,new.created_at) is distinct from
    (old.id,old.org_id,old.kind,old.destination,old.created_at) then
  raise exception 'recipient identity is immutable';
 end if;
 return new;
end;
$$;
create trigger verified_recipients_identity before update or delete on verified_recipients
for each row execute function retain_recipient_identity();
