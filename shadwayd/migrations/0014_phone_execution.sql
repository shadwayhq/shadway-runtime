-- Phone execution: the storage the Retell-backed phone provider, the Twilio
-- number-supply provisioner, the per-agent number pool, and the two webhook edges
-- need to run managed telephony end to end. A number is bought and owned in our
-- Twilio account, imported into Retell, and assigned to one agent at a time; it
-- persists across that agent's tasks, drains when the agent stops wanting it, and
-- returns to an org pool for reuse or is released permanently.
--
-- The resource_type ('phone_number') and addon ('phone') this needs already exist
-- from 0010/0012, so this migration adds only the phone-domain tables plus the
-- declarative capability config the convergence loop reconciles against.

-- ── agents / agent_revisions: declarative capability config ──────────────────
-- capabilities[] stays the authoritative membership set the mandate-grant path
-- reads; capability_config is optional per-capability desired configuration for
-- those members (e.g. {"phone": {"area_code": "415"}}). It is a pinned field: a
-- change writes a new agent revision and the head mirrors its current revision,
-- so a mandate reproduces exactly the configuration in force when it started. The
-- service enforces keys(capability_config) ⊆ capabilities.
alter table agents          add column capability_config jsonb not null default '{}';
alter table agent_revisions add column capability_config jsonb not null default '{}';

-- ── phone_numbers ────────────────────────────────────────────────────────────
-- The org-level number pool, the per-agent assignment, and the public projection
-- (the pn_ id IS the public resource id) in one row per number. The backing
-- managed_resources row (resource_id) stays authoritative for the provisioning
-- lifecycle — provisioning, active, suspended, failed, releasing, released — and
-- holds the sealed Twilio PN SID and SIP credentials. This table owns only the
-- phone-domain assignment state machine, so the two are never redundant:
--
--   available → assigning → assigned            (draw from pool, bind at Retell)
--   assigned  → draining                        (agent dropped the capability;
--                                                 existing mandates keep using it)
--   draining  → unassigning → quarantined       (no live task pins remain; unbind)
--   quarantined → available                     (cooldown elapsed; safe to reuse)
--
-- Draining is what protects a running mandate: removing phone from an agent must
-- not unbind the number out from under a task that still pins it. A number is a
-- durable identity — a callback tomorrow must not reach a different agent — so it
-- re-enters the pool only after quarantine.
create table phone_numbers (
  id                text        primary key check (id ~ '^pn_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id            text        not null references organizations (id),
  mode              text        not null check (mode in ('live', 'test')),
  resource_id       text        not null references managed_resources (id),
  e164              text        not null default '',
  assignment_status text        not null default 'provisioning' check (assignment_status in
                      ('provisioning', 'available', 'assigning', 'assigned',
                       'draining', 'unassigning', 'quarantined', 'released')),
  -- The agent this number currently serves. desired_agent_id is what convergence
  -- is steering toward; assigned_agent_id is the binding Retell actually has, so
  -- the two differ only while an assign/unassign is in flight.
  assigned_agent_id text        references agents (id),
  desired_agent_id  text        references agents (id),
  -- Reserved for per-assignment Retell voice agents (v2); empty in v1, where every
  -- number binds the one deployment-configured default agent.
  voice_agent_ref   text        not null default '',
  quarantined_until timestamptz,
  last_error        text        not null default '',
  created_at        timestamptz not null default now(),
  updated_at        timestamptz not null default now()
);
-- One number per E.164, and one number per agent at a time (v1).
create unique index phone_numbers_e164_idx on phone_numbers (e164) where e164 <> '';
create unique index phone_numbers_agent_idx on phone_numbers (assigned_agent_id)
  where assigned_agent_id is not null;
create unique index phone_numbers_resource_idx on phone_numbers (resource_id);
-- The pool scan: available/quarantined rows the converger draws from and ages out.
create index phone_numbers_pool_idx on phone_numbers (org_id, mode, assignment_status, created_at);
-- Public list order: newest first, id-tiebroken.
create index phone_numbers_list_idx on phone_numbers (org_id, mode, created_at desc, id desc);

-- ── phone_calls ──────────────────────────────────────────────────────────────
-- The phone provider's call record: one row per outbound call attempt, keyed by
-- the loop's stable operation id (also written into Retell call metadata as
-- shadway_operation_id, so an ambiguous create can be adopted from a webhook that
-- echoes it even when the create response never returned a call_id). Inbound calls
-- are recorded here too, on call_started, keyed "inbound:<call_id>" — the pre-call
-- decision hook writes nothing because no call object exists yet.
--
-- agent_id and phone_number_id are historical snapshots: the call belongs to that
-- agent and number even after either is reassigned. provider_call_id is Retell's
-- id, set once known. status is a normalized transport lifecycle whose transitions
-- are monotonic (enforced in the store), so a delayed duplicate call_started can
-- never regress an already-ended call.
create table phone_calls (
  operation_id     text        primary key,
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  task_id          text        references tasks (task_id),
  agent_id         text        references agents (id),
  phone_number_id  text        references phone_numbers (id),
  ref              text        not null default '',
  action           text        not null default '',
  direction        text        not null default 'outbound' check (direction in ('outbound', 'inbound')),
  status           text        not null default 'attempting' check (status in
                     ('attempting', 'registered', 'ongoing', 'ended', 'not_connected', 'error', 'rejected')),
  error_code       text        not null default '',
  provider_call_id text        not null default '',
  from_number      text        not null default '',
  to_number        text        not null default '',
  request_hash     text        not null default '',
  attempted_at     timestamptz not null default now(),
  updated_at       timestamptz not null default now()
);
create index phone_calls_task_idx on phone_calls (org_id, mode, task_id);
-- One call owns one Retell id (shared platform account, v1): unique where set. The
-- outbound-event correlator and inbound recorder both resolve by this id.
create unique index phone_calls_provider_id_idx on phone_calls (provider_call_id)
  where provider_call_id <> '';
