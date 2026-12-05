-- Composer-created one-off configurations are still ordinary agent heads whose
-- immutable agent_revision is pinned by a mandate. Classification keeps them
-- out of the reusable Agent directory without inventing a second snapshot type.
alter table agents
  add column kind text not null default 'reusable'
    check (kind in ('reusable', 'adhoc')),
  add column visibility text not null default 'directory'
    check (visibility in ('directory', 'hidden')),
  add column managed_by text not null default 'user'
    check (managed_by in ('user', 'composer'));

alter table agents
  add constraint agents_classification_valid check (
    (kind = 'reusable' and visibility = 'directory' and managed_by = 'user')
    or
    (kind = 'adhoc' and visibility = 'hidden' and managed_by = 'composer')
  );

create index agents_directory_list_idx
  on agents (org_id, mode, created_at desc, id desc)
  where visibility = 'directory';
