-- Operational plan revisions are immutable. Commercial charges and allowances
-- remain in Metronome; no rows are backfilled for existing beta organizations.
create table plan_entitlements (
 version text primary key,
 org_id text not null references organizations(id),
 plan text not null check (plan in ('sandbox','developer','scale','enterprise')),
 effective_at timestamptz not null,
 limits jsonb not null check (jsonb_typeof(limits)='object'),
 created_at timestamptz not null default now(),
 unique (org_id,effective_at)
);
create index plan_entitlements_effective on plan_entitlements(org_id,effective_at desc);
create trigger plan_entitlements_append_only before update or delete on plan_entitlements
 for each row execute function append_only();
