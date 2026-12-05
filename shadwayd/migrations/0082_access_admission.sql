-- Admission lives in the application database; Clerk remains identity-only.
create table access_requests (
 id text primary key,
 email text not null unique check (email = lower(trim(email))),
 reason text not null check (length(reason) between 1 and 2000),
 status text not null default 'pending' check (status in ('pending','invited','joined','ignored')),
 created_at timestamptz not null default now(),
 invited_at timestamptz
);
create index access_requests_queue on access_requests (created_at desc, id);
create table invitations (
 id text primary key,
 email text not null,
 token_hash bytea not null unique,
 expires_at timestamptz not null,
 accepted_at timestamptz,
 accepted_by text,
 revoked_at timestamptz,
 sent_at timestamptz,
 created_at timestamptz not null default now()
);
create index invitations_email on invitations (email);
-- Fixed-size time buckets across replicas; pruned on subsequent submissions.
create table admission_rate_limits (
 bucket text primary key,
 hits integer not null,
 expires_at timestamptz not null
);
