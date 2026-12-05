-- Evidence source instances and the retrieval audit trail.
--
-- A source instance is a queryable body of information a connection exposes:
-- one organization's Gmail mailbox, its public web access, its uploads. The
-- id is durable because signed mandates reference it; the built-in ids are
-- derived from the organization ("src_public_web_<org>", "src_human_<org>",
-- with a "_test" suffix in test mode) and so fit a wider pattern than the
-- random Crockford ids elsewhere.
--
-- A retrieval request row is the operator-facing account of one search or
-- fetch a durable step ran: which instance, what the gateway ruled, and what
-- it cost. It never holds queries, titles, or snippets; only digests.

create table source_instances (
  id               text        primary key check (id ~ '^src_[A-Za-z0-9_]{6,80}$'),
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  kind             text        not null check (kind in (
                     'public_web', 'gmail', 'google_drive', 'slack', 'github', 'sharepoint',
                     'structured_system', 'policy_corpus', 'human')),
  -- connection_id is the managed resource or connection the instance runs
  -- under. Empty for built-ins that need no connection.
  connection_id    text        not null default '',
  status           text        not null check (status in ('active', 'requires_action', 'disabled')),
  -- scope is the instance ceiling as source.Scope JSON. No mandate grant
  -- reaches outside it.
  scope            jsonb       not null default '{}'::jsonb,
  -- descriptor is the adapter's source.Descriptor JSON, recorded when the
  -- instance was created or last verified.
  descriptor       jsonb       not null,
  display_name     text        not null default '' check (length(display_name) <= 200),
  created_at       timestamptz not null,
  updated_at       timestamptz not null,
  last_verified_at timestamptz
);

create index source_instances_org_idx on source_instances (org_id, mode, created_at, id);

-- One connection backs at most one instance of a kind: repairing a
-- connection updates the instance instead of adding another.
create unique index source_instances_connection_idx
  on source_instances (org_id, mode, kind, connection_id)
  where connection_id <> '';

create table retrieval_requests (
  id                 text        primary key check (id ~ '^rtq_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id             text        not null references organizations (id),
  mode               text        not null check (mode in ('live', 'test')),
  task_id            text        not null references tasks (task_id),
  operation_id       text        not null,
  source_instance_id text        not null,
  kind               text        not null check (kind in ('search', 'fetch', 'query', 'lookup')),
  allowed            boolean     not null,
  reason             text        not null,
  -- request_digest is the hex SHA-256 of the query or the fetched ref.
  request_digest     text        not null check (request_digest ~ '^[0-9a-f]{64}$'),
  candidate_count    integer     not null default 0 check (candidate_count >= 0),
  artifact_id        text        references artifacts (id),
  cost_nano_usd      bigint      not null default 0 check (cost_nano_usd >= 0),
  error              text        not null default '',
  created_at         timestamptz not null,
  unique (task_id, operation_id)
);

create index retrieval_requests_task_idx on retrieval_requests (task_id, created_at, id);
