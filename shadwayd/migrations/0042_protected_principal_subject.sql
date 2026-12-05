-- API keys rotate, but the person subject holding organization-owned protected
-- values must remain stable. This indirection maps an organization to that
-- canonical subject while memberships continue to record the individual actor
-- used for each access event.
create table protected.principal_subjects (
  org_id     text primary key check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  subject_id text not null unique references protected.subjects (id),
  created_at timestamptz not null default now()
);

do $$ begin
  if exists (select 1 from pg_roles where rolname = 'shadwayd_protected') then
    execute 'grant select, insert, update, delete on protected.principal_subjects to shadwayd_protected';
  end if;
end $$;
