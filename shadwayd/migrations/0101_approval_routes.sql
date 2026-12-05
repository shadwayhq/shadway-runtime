-- Routed approvals: who is asked, who backs them up, and what happens when
-- nobody answers.
--
-- The route itself is signed into the mandate. When the runtime raises an
-- approval (or an operation raises an approval need) the route that governs
-- it is copied here, one row per ask, so deciding, notifying and escalating
-- read one small row instead of re-verifying the signed document.

-- 'skipped' is a routed approval nobody answered whose no-answer rule was to
-- go on without the action. It is terminal, like 'expired'.
alter table approvals drop constraint approvals_status_check;
alter table approvals add constraint approvals_status_check
  check (status in ('pending', 'approved', 'rejected', 'expired', 'canceled', 'skipped'));

-- Who the paused action reaches, as the runtime resolved it. It groups clean
-- approvals by counterparty for autonomy suggestions and is never projected.
alter table approvals add column audience text[] not null default '{}';

create table approval_routes (
  id            text        primary key,
  org_id        text        not null references organizations (id),
  mode          text        not null check (mode in ('live', 'test')),
  -- Exactly one of approval_id and need_id: a loop approval or an operation's
  -- approval need.
  approval_id   text        unique references approvals (id) on delete cascade,
  need_id       text        unique references operation_needs (id) on delete cascade,
  tier          text        not null default ''
                check (tier in ('', 'none', 'low', 'moderate', 'high', 'critical')),
  assignee_kind text        not null check (assignee_kind in ('person', 'role')),
  assignee_ref  text        not null check (char_length(assignee_ref) between 1 and 200),
  backup_kind   text        check (backup_kind in ('person', 'role')),
  backup_ref    text        check (char_length(backup_ref) between 1 and 200),
  -- notify_at is when the backup is asked: the request time plus the route's
  -- delay, moved to the next working-hours opening when the route has them.
  notify_at     timestamptz,
  escalated_at  timestamptz,
  -- settled_at marks a route whose ask was decided before its backup was due,
  -- so the escalation sweep stops considering it.
  settled_at    timestamptz,
  working_hours jsonb,
  on_timeout    text        not null default ''
                check (on_timeout in ('', 'wait', 'skip', 'fallback')),
  fallback      text        not null default '' check (char_length(fallback) <= 500),
  -- The signed route exactly as the runtime carried it, for audit.
  route         jsonb       not null,
  created_at    timestamptz not null default now(),
  check ((approval_id is null) <> (need_id is null)),
  check ((backup_kind is null) = (backup_ref is null)),
  check ((backup_ref is null) = (notify_at is null)),
  check (escalated_at is null or notify_at is not null)
);
-- The escalation sweep claims due rows in notify_at order.
create index approval_routes_escalation_due_idx on approval_routes (notify_at)
  where escalated_at is null and settled_at is null and notify_at is not null;
create index approval_routes_assignee_idx on approval_routes (org_id, mode, assignee_kind, assignee_ref);
create index approval_routes_backup_idx on approval_routes (org_id, mode, backup_kind, backup_ref)
  where backup_ref is not null;

-- A workspace's approval defaults, per mode because roles are per mode. The
-- routes are copied into a mandate's authority when it names none of its
-- own; they never reroute a mandate already signed.
create table workspace_approval_settings (
  org_id     text        not null references organizations (id),
  mode       text        not null check (mode in ('live', 'test')),
  routes     jsonb       not null default '[]',
  updated_by text        not null,
  updated_at timestamptz not null default now(),
  primary key (org_id, mode)
);
