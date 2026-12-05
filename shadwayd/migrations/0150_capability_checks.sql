-- First-use checks for a published action revision.
--
-- Before an action revision makes its first real change, the runtime proves
-- that every app it uses is connected and has the permissions the app needs,
-- without changing anything. The result is stored per revision so the check
-- runs once, not once per job. Revisions themselves are immutable, so the
-- check lives beside them.
--
-- No row means the revision has not been checked. The first firing to reach
-- it claims the check atomically (status 'checking' with a lease); others that
-- arrive meanwhile wait without writing. A claim whose holder died is taken
-- over once its lease expires. A failure blocks writes until it may be retried
-- (retry_after), so reconnecting an app lets the action run again.
create table capability_revision_checks (
  revision_id  text        primary key references capability_revisions (id),
  org_id       text        not null references organizations (id),
  mode         text        not null check (mode in ('live', 'test')),
  status       text        not null check (status in ('checking', 'passed', 'failed')),
  -- The firing (operation) that holds or last held the claim.
  claimed_by   text        not null,
  lease_until  timestamptz,
  retry_after  timestamptz,
  code         text        not null default '',
  message      text        not null default '',
  checked_at   timestamptz,
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);
