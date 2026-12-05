-- Daily approval digests. A person opts in per workspace; the digest groups
-- the approvals waiting on them with links to decide each group at once. It
-- adds to the per-approval emails rather than replacing them, so turning it
-- on never makes an approval quieter.
alter table notification_preferences
  add column approval_digest text not null default 'off' check (approval_digest in ('off', 'daily'));

-- One digest per person, workspace and UTC day. The row is claimed before the
-- send and settled after it, so several workers and a crash between the two
-- never send a day's digest twice; a claim whose lease lapsed is retried.
create table approval_digests (
  org_id           text        not null references organizations (id),
  user_id          text        not null,
  digest_date      date        not null,
  status           text        not null default 'claimed'
                   check (status in ('claimed', 'sent', 'skipped', 'failed')),
  approvals        integer     not null default 0,
  attempts         integer     not null default 1,
  lease_expires_at timestamptz not null,
  detail           text,
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now(),
  primary key (org_id, user_id, digest_date)
);
