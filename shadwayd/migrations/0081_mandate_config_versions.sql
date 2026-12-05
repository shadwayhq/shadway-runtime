-- Configuration history is independent of authority history. Existing signed
-- authority documents seed the current effective configuration.
alter table mandates add column config_version integer not null default 1 check (config_version >= 1);

create table mandate_config_versions (
  mandate_id text not null references mandates(id),
  version integer not null check(version >= 1),
  org_id text not null references organizations(id),
  mode text not null check(mode in ('live','test')),
  authority_version integer not null,
  guidance text[] not null,
  deadline timestamptz,
  expires_at timestamptz,
  signed_document jsonb not null,
  created_by text not null references actors(id),
  reason text not null,
  created_at timestamptz not null default now(),
  primary key(mandate_id, version)
);
create trigger mandate_config_versions_append_only before update or delete on mandate_config_versions
  for each row execute function append_only();

insert into mandate_config_versions(mandate_id,version,org_id,mode,authority_version,guidance,deadline,expires_at,signed_document,created_by,reason)
select m.id,1,m.org_id,m.mode,m.authority_version,m.guidance,m.deadline,m.expires_at,av.signed_document,m.created_by,'Initial configuration history'
from mandates m join mandate_authority_versions av on av.mandate_id=m.id and av.version=m.authority_version;

-- Preserve the existing authority-amendment API: every authority replacement
-- also records an effective configuration, under the same mandate row lock.
create function record_authority_configuration() returns trigger language plpgsql as $$
declare head mandates; next_version integer;
begin
  select * into head from mandates where id=new.mandate_id for update;
  next_version := head.config_version;
  if exists(select 1 from mandate_config_versions where mandate_id=head.id and version=next_version) then
    next_version := next_version + 1;
  end if;
  insert into mandate_config_versions(mandate_id,version,org_id,mode,authority_version,guidance,deadline,expires_at,signed_document,created_by,reason)
  values(head.id,next_version,head.org_id,head.mode,new.version,head.guidance,head.deadline,head.expires_at,new.signed_document,new.created_by,'Authority replacement');
  update mandates set config_version=next_version where id=head.id;
  return new;
end $$;
create trigger authority_configuration after insert on mandate_authority_versions
  for each row execute function record_authority_configuration();

create function keep_mandate_objective() returns trigger language plpgsql as $$
begin
  if new.objective is distinct from old.objective then
    raise exception 'mandate objective is immutable';
  end if;
  return new;
end $$;
create trigger mandate_objective_immutable before update of objective on mandates
  for each row execute function keep_mandate_objective();
