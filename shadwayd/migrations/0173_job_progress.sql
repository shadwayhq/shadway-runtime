-- What a person sees of a job's work plan: "2 of 6 booked", what it is doing
-- now, why it is stuck, and the item list behind Details. The agent's
-- checkpoint holds the plan, but reading it means decoding the whole task
-- state; this row is the plan's projection, rewritten in the same
-- transaction as the checkpoint and only when its digest changes, so a quiet
-- wake writes nothing here.
create table job_progress (
  mandate_id     text        primary key references mandates (id),
  org_id         text        not null references organizations (id),
  mode           text        not null check (mode in ('live', 'test')),
  items_total    integer     not null check (items_total >= 0),
  items_done     integer     not null check (items_done between 0 and items_total),
  items_blocked  integer     not null check (items_blocked between 0 and items_total),
  active_title   text,
  blocked_reason text,
  items          jsonb       not null check (jsonb_typeof(items) = 'array'),
  digest         text        not null,
  updated_at     timestamptz not null default now()
);
