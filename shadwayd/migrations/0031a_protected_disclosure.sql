-- The disclosure half of the protected-data plane: the standing consent a person
-- grants, the immutable per-intent authorizations that consent (or an approval)
-- produces, and the idempotent attempts that carry a value from ciphertext to a
-- sink. Together with 0030a's access_events they are the durable record behind the
-- rule: disclosure is a deterministic, individually governed child action, and
-- every state change is recorded in the same transaction as the mutation it
-- describes.
--
-- Three tables, three different immutability postures on purpose:
--
--   consent_rules   the user-visible "Permissions" list, mutable only by
--                   revocation (revoked_at). This is where durability lives: a
--                   rule outlives any one disclosure and auto-decides later ones.
--   authorizations  one immutable decision per intent. Never rewritten, never
--                   reused: a later intent for the same slot and destination gets
--                   its own row, auto-decided by the rule. Append-only trigger.
--   attempts        the idempotent execution record, keyed by the intent's attempt
--                   key. This one IS updated as an attempt moves requested ->
--                   materialized -> delivered, so it is not append-only; the audit
--                   immutability lives in access_events instead.
--
-- All three sit in schema `protected`, so 0030a's default privileges already grant
-- the protected role its access; the guarded block at the end covers the case
-- where a superuser (CI) applied the migration rather than the migrator.

-- ── consent_rules ────────────────────────────────────────────────────────────
-- Standing consent: "Acme may use my Aetna member ID with aetna.com." A rule is
-- scoped to one subject, one slot, and one sink, and matches a destination by
-- pattern. requires_approval lets a person allow a destination but still be asked
-- to confirm each use. A rule is retired by stamping revoked_at, never deleted, so
-- the audit trail of what was once permitted survives.
create table protected.consent_rules (
  id                  text        primary key check (id ~ '^pcr_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id              text        not null check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  subject_id          text        not null references protected.subjects (id),
  slot_id             text        not null references protected.slots (id),
  sink                text        not null check (sink in (
                        'browser_field', 'phone_counterparty', 'api_field', 'upload')),
  -- The destination this rule permits, as a pattern the broker matches a
  -- canonical destination against: an exact origin/host/number, or a leading
  -- "*." to permit a domain and its subdomains.
  destination_pattern text        not null check (length(destination_pattern) between 1 and 255),
  projection          text        not null check (length(projection) between 1 and 32),
  requires_approval   boolean     not null default false,
  created_by          text        not null check (created_by ~ '^act_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  created_at          timestamptz not null default now(),
  revoked_at          timestamptz
);
-- The broker's hot path: find the live rules for a subject's slot and sink.
create index consent_rules_lookup_idx
  on protected.consent_rules (subject_id, slot_id, sink)
  where revoked_at is null;

-- ── authorizations ───────────────────────────────────────────────────────────
-- One immutable decision covering exactly one intent. The intent is stored as
-- jsonb (it holds only references and policy choices, never a value), so the audit
-- reads back the precise thing that was allowed or refused. decided_by names what
-- ruled: consent_rule:<id>, approval:<id>, or policy_default. status is terminal
-- when written; an authorization is never moved to a different decision, and
-- expiry is judged at use time against expires_at rather than by rewriting the
-- row. The append-only trigger enforces that.
create table protected.authorizations (
  id           text        primary key check (id ~ '^pauth_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id       text        not null check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  mode         text        not null check (mode in ('live', 'test')),
  subject_id   text        not null references protected.subjects (id),
  value_id     text        not null references protected.values (id),
  intent       jsonb       not null,
  status       text        not null check (status in ('authorized', 'denied')),
  decided_by   text        not null check (length(decided_by) between 1 and 128),
  reason       text        not null default '' check (length(reason) <= 512),
  expires_at   timestamptz,
  created_at   timestamptz not null default now()
);
create index authorizations_value_idx on protected.authorizations (value_id, created_at desc);
create trigger authorizations_append_only
  before update or delete on protected.authorizations
  for each row execute function protected.append_only();

-- ── attempts ─────────────────────────────────────────────────────────────────
-- The idempotent execution record for one disclosure. attempt_key is the hash of
-- the six intent fields that make an attempt "the same" (child operation, value,
-- capability, field, destination, projection), so a crash replay of the same
-- child operation finds this row and rematerializes rather than disclosing twice.
-- authorization_id records which decision first created the attempt; because a
-- replay produces a fresh (still auto-decided) authorization for the same intent,
-- two authorizations can legitimately reference one attempt_key. Unlike the other
-- two tables this row is updated in place as the attempt advances, which is why
-- the immutable account of those transitions lives in access_events.
create table protected.attempts (
  attempt_key      text        primary key check (length(attempt_key) between 1 and 128),
  authorization_id text        not null references protected.authorizations (id),
  org_id           text        not null check (org_id ~ '^org_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  mode             text        not null check (mode in ('live', 'test')),
  subject_id       text        not null,
  value_id         text        not null,
  status           text        not null check (status in (
                     'requested', 'materialized', 'delivered', 'delivery_unknown', 'failed')),
  last_error       text        not null default '' check (length(last_error) <= 1024),
  requested_at     timestamptz not null default now(),
  materialized_at  timestamptz,
  delivered_at     timestamptz
);
create index attempts_value_idx on protected.attempts (value_id, requested_at desc);

-- Grant the protected role its access on the three tables above when a superuser
-- (CI) applied this migration; when the migrator applied it, 0030a's ALTER DEFAULT
-- PRIVILEGES already covered them. Guarded by role existence, like 0030a.
do $$
begin
  if exists (select 1 from pg_roles where rolname = 'shadwayd_protected') then
    execute 'grant select, insert, update, delete on all tables in schema protected to shadwayd_protected';
    execute 'grant usage, select on all sequences in schema protected to shadwayd_protected';
  end if;
end;
$$;
