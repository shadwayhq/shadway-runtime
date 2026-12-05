#!/usr/bin/env bash
# Assert the PostgreSQL authorization boundary expected by Shadway and Atlas.
set -euo pipefail

url="${SHADWAYD_APP_SUPERUSER_DSN:?SHADWAYD_APP_SUPERUSER_DSN is required}"

psql "$url" -v ON_ERROR_STOP=1 <<'SQL'
do $$
begin
  if not has_schema_privilege('shadwayd_app', 'public', 'usage') then
    raise exception 'shadwayd_app lacks USAGE on public';
  end if;
  if has_schema_privilege('shadwayd_app', 'public', 'create') then
    raise exception 'shadwayd_app has CREATE on public';
  end if;
  if not (has_table_privilege('shadwayd_app', 'public.organizations', 'select')
          and has_table_privilege('shadwayd_app', 'public.organizations', 'insert')
          and has_table_privilege('shadwayd_app', 'public.organizations', 'update')
          and has_table_privilege('shadwayd_app', 'public.organizations', 'delete')) then
    raise exception 'shadwayd_app lacks application DML privileges';
  end if;
  if has_schema_privilege('shadwayd_app', 'protected', 'usage')
     or has_schema_privilege('shadwayd_app', 'atlas', 'usage') then
    raise exception 'shadwayd_app can access protected or atlas';
  end if;
  if not has_schema_privilege('shadwayd_protected', 'protected', 'usage') then
    raise exception 'shadwayd_protected lacks USAGE on protected';
  end if;
  if has_schema_privilege('shadwayd_protected', 'public', 'usage')
     or has_schema_privilege('shadwayd_protected', 'atlas', 'usage') then
    raise exception 'shadwayd_protected can access public or atlas';
  end if;
  if not (has_schema_privilege('shadwayd_migrator', 'atlas', 'usage')
          and has_schema_privilege('shadwayd_migrator', 'atlas', 'create')) then
    raise exception 'shadwayd_migrator does not control atlas';
  end if;
  if to_regclass('atlas.atlas_schema_revisions') is null then
    raise exception 'Atlas revision table is missing';
  end if;
  if to_regclass('public.schema_migrations') is not null then
    raise exception 'legacy schema_migrations table exists';
  end if;
end;
$$;
SQL
