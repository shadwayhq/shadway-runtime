-- Email notifications for people in a workspace.
--
-- Preferences belong to a person (a Clerk user) within one workspace, not to
-- the workspace, so two members can choose differently. No row means the
-- defaults below; the outbox enqueue repeats them with coalesce, so the two must
-- move together. 'mine' means tasks the person created, 'all' means every task
-- in the workspace. Approval emails default to 'all' because an approval nobody
-- sees stalls the task.
create table notification_preferences (
  org_id        text        not null references organizations (id),
  user_id       text        not null,
  approvals     text        not null default 'all' check (approvals in ('mine', 'all', 'off')),
  task_finished text        not null default 'off' check (task_finished in ('mine', 'all', 'off')),
  task_failed   text        not null default 'mine' check (task_failed in ('mine', 'all', 'off')),
  updated_at    timestamptz not null default now(),
  primary key (org_id, user_id)
);

-- One email to one person about one event. Rows are written in the same
-- transaction as the event, with preferences resolved at that moment, so a
-- later preference change never rewrites who an old event reached. The
-- (event_id, user_id) pair keeps an idempotent event append from doubling mail.
-- 'pending' covers both the first attempt and scheduled retries; 'failed' is
-- terminal after the dispatcher gives up, and 'skipped' records why nothing was
-- sent (no verified address, email not configured, approval already resolved).
create table notification_deliveries (
  id               text        primary key,
  org_id           text        not null references organizations (id),
  event_id         text        not null references events (id) on delete cascade,
  user_id          text        not null,
  kind             text        not null check (kind in ('approval', 'task_finished', 'task_failed')),
  status           text        not null default 'pending' check (status in ('pending', 'sent', 'failed', 'skipped')),
  attempts         integer     not null default 0,
  next_attempt_at  timestamptz not null default now(),
  lease_token      text,
  lease_expires_at timestamptz,
  last_error       text,
  sent_at          timestamptz,
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now(),
  unique (event_id, user_id)
);
create index notification_deliveries_due_idx on notification_deliveries (next_attempt_at)
  where status = 'pending';

-- The last time each person asked for a test email. It rate-limits the test
-- endpoint without touching preferences, so asking for a test never makes a
-- person's defaults look saved.
create table notification_test_sends (
  org_id  text        not null references organizations (id),
  user_id text        not null,
  sent_at timestamptz not null,
  primary key (org_id, user_id)
);
