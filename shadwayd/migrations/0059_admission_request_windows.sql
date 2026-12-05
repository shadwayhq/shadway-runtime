-- Bounded operational counters: two current UTC windows per organization.
-- These are admission state, not usage or commercial balances.
create table admission_request_windows (
 org_id text not null references organizations(id),
 window_kind text not null check (window_kind in ('minute','second')),
 window_start timestamptz not null,
 requests bigint not null check (requests >= 0),
 primary key (org_id,window_kind)
);
