-- Durable identity-provider bindings. Authentication providers identify their
-- own organizations and users; these rows bind those identities to Shadway's
-- tenant and audit identities without making provider identifiers tenant IDs.
create table federated_organizations (
  provider             text        not null,
  external_organization_id text     not null,
  organization_id      text        not null references organizations (id),
  created_at           timestamptz not null default now(),
  primary key (provider, external_organization_id),
  unique (provider, organization_id)
);

create table federated_users (
  provider         text        not null,
  external_user_id text        not null,
  organization_id  text        not null references organizations (id),
  actor_id          text        not null references actors (id),
  created_at        timestamptz not null default now(),
  primary key (provider, external_user_id, organization_id),
  unique (provider, actor_id)
);

-- The provider delivery id is the durable idempotency key. We retain only a
-- payload digest, not the identity payload itself.
create table federated_webhook_events (
  provider       text        not null,
  event_id       text        not null,
  event_type     text        not null,
  payload_sha256 bytea       not null,
  received_at    timestamptz not null default now(),
  primary key (provider, event_id)
);
