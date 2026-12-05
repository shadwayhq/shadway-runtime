-- ── audit_events ─────────────────────────────────────────────────────────────
-- One row per successful mutating API call, so a workspace admin can see who
-- changed what. The API middleware writes it after the handler returns, keyed
-- on the contract operation, so a new endpoint is covered without handler code.
--
-- Rows carry who (a Clerk user or an API key), what (a stable dotted action and
-- its target), and where from (IP, user agent, request id). They never carry a
-- request or response body: those can hold secrets and protected values.
--
-- Unlike events, audit rows are workspace-scoped, not mandate-scoped, and are
-- not part of any signed ledger.
create table audit_events (
  id            text        primary key check (id ~ '^aud_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id        text        not null references organizations (id),
  mode          text        not null check (mode in ('live', 'test')),
  action        text        not null check (action ~ '^[a-z_]+(\.[a-z_]+)+$'),
  operation_id  text        not null,
  target_type   text        not null,
  target_id     text,
  actor_type    text        not null check (actor_type in ('user', 'api_key')),
  actor_user_id text,
  actor_id      text,
  api_key_id    text        references api_keys (id),
  ip            inet,
  user_agent    text,
  request_id    text        not null,
  status        integer     not null check (status between 200 and 299),
  created_at    timestamptz not null default now(),
  -- The actor columns must agree with actor_type, so a reader can trust the
  -- type without re-deriving it from which id is set.
  check (actor_type <> 'user' or actor_user_id is not null),
  check (actor_type <> 'api_key' or api_key_id is not null)
);

-- The list endpoint pages newest first within one org; mode is filtered on
-- the scanned rows because nearly every workspace is live-heavy.
create index audit_events_org_created_idx on audit_events (org_id, created_at desc, id desc);
create index audit_events_org_action_idx on audit_events (org_id, action);
