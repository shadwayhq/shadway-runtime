-- Task-scoped aliases: the only handle the model ever sees for a protected value.
-- An alias ("aetna_member_id") is minted per task and maps to one immutable value
-- version. It carries no org, subject, or version in its text, so it is safe to
-- render into a prompt and means nothing outside the task that minted it. The
-- runtime resolves an alias back to its value id before it builds a disclosure
-- intent; that mapping lives here, never in the model's context.
--
-- The binding pins a value_id, not just a slot, on purpose. A task's reasoning must
-- be stable across a DBOS replay and across a mid-task supersede: the alias the
-- model saw at wake 3 must resolve to the same version at wake 30, even if a newer
-- value has since been written under the slot. Re-minting for a new task picks up
-- whatever is current then.
--
-- This sits in schema `protected`, so 0030a's default privileges already grant the
-- protected role its access; the guarded block at the end covers a superuser (CI)
-- applying the migration instead of the migrator.
create table protected.aliases (
  id         text        primary key check (id ~ '^palia_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id     text        not null check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  mode       text        not null check (mode in ('live', 'test')),
  -- The task the alias is scoped to. It names a public.tasks row but is not an FK
-- (see the isolation note in 0030a): the protected schema takes no references into
  -- public. The application keeps it consistent.
  task_id    text        not null check (task_id ~ '^[a-z][a-z0-9]{1,7}_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  subject_id text        not null references protected.subjects (id),
  slot_id    text        not null references protected.slots (id),
  -- The immutable value version this alias resolves to, pinned at mint time so the
  -- binding is stable for the life of the task.
  value_id   text        not null references protected.values (id),
  -- The model-facing token. Matches protecteddata.aliasPattern so an alias that
  -- reaches a prompt is always a valid, self-contained handle.
  alias      text        not null check (alias ~ '^[a-z][a-z0-9_]{0,63}$'),
  created_at timestamptz not null default now(),
  -- One alias per slot per task (a slot is addressed by one stable handle), and
  -- one meaning per alias per task (a handle resolves to one binding). Minting is
  -- idempotent against the first of these; the second guarantees the model can
  -- never see the same token stand for two values.
  unique (task_id, slot_id),
  unique (task_id, alias)
);
create index aliases_task_idx on protected.aliases (task_id);

-- Subject resolution needs to find every subject an actor may act on, to build a
-- task's inventory. 0030 indexed memberships only by (subject, actor) through the
-- unique constraint; this covers the reverse lookup the runtime does each wake.
create index subject_memberships_actor_idx on protected.subject_memberships (actor_id);

do $$
begin
  if exists (select 1 from pg_roles where rolname = 'shadwayd_protected') then
    execute 'grant select, insert, update, delete on protected.aliases to shadwayd_protected';
  end if;
end;
$$;
