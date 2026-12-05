-- Discoveries: the first-run read that finds jobs Shadway can do for one
-- person. One row per person per workspace and mode. It holds only what the
-- read concluded (a profile, the suggested jobs, counts); message content is
-- read in memory and never stored.
create table discoveries (
 id text primary key,
 org_id text not null references organizations(id),
 mode text not null check (mode in ('live','test')),
 -- user_id is the human the read belongs to (the Clerk user id), never a
 -- machine actor: suggestions come from their own mailbox.
 user_id text not null,
 -- state is what Home shows. queued and running are claimable by a runner;
 -- done and failed are settled until the next start.
 state text not null check (state in ('queued','running','done','failed')),
 -- stage is how far the current run got, so a runner that picks up a dead
 -- run skips work already concluded (the website read) and redoes the rest.
 stage text not null default 'start' check (stage in ('start','website','mail','analyze','done')),
 -- inputs the run was started with: the person's own address and name as
 -- the dashboard knows them, the mailbox to read, and their answer to "Where
 -- do you work?" when the address says nothing about it.
 email text not null default '',
 display_name text not null default '',
 time_zone text not null default '',
 mailbox_id text,
 work_hint text not null default '',
 counts jsonb not null default '{}'::jsonb,
 profile jsonb not null default '{}'::jsonb,
 found jsonb not null default '[]'::jsonb,
 ready jsonb not null default '[]'::jsonb,
 dismissed text[] not null default '{}',
 -- generation increments on every restart, so a runner still finishing an
 -- older run cannot overwrite the newer one's results.
 generation integer not null default 1 check (generation > 0),
 attempts integer not null default 0 check (attempts >= 0),
 lease_owner text,
 lease_until timestamptz,
 last_error text not null default '',
 started_at timestamptz not null default now(),
 updated_at timestamptz not null default now(),
 finished_at timestamptz
);
create unique index discoveries_person_idx on discoveries (org_id, mode, user_id);
-- The runner's queue: unsettled rows, cheap to scan.
create index discoveries_runnable_idx on discoveries (updated_at) where state in ('queued','running');
