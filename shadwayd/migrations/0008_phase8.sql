-- Phase 8 records the runtime's recovery decision in the same immutable,
-- hash-chained row as the action it follows. NULL preserves old ledger rows.
alter table ledger_entries add column recovery jsonb;

-- Claims retain immutable, value-level provenance and freshness. The existing
-- facts table remains the current projection used by public reads.
create table claims (
  id               text        primary key,
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  mandate_id       text        not null references mandates (id),
  key              text        not null,
  value            jsonb,
  origin           text        not null check (origin in ('observed', 'asserted', 'derived', 'unknown')),
  state            text        not null check (state in ('unverified', 'verified', 'stale', 'contradicted')),
  provenance       jsonb       not null default '[]',
  observed_at      timestamptz not null,
  valid_until      timestamptz,
  counterparty_id  text        references counterparties (id),
  parent_claim_ids text[]      not null default '{}',
  created_at       timestamptz not null default now()
);
create index claims_mandate_key_idx on claims (mandate_id, key, observed_at desc);
create trigger claims_append_only before update or delete on claims
  for each row execute function append_only();

alter table facts add column claim_id text references claims (id);
alter table facts add column valid_until timestamptz;
alter table facts add column counterparty_id text references counterparties (id);
alter table facts drop constraint facts_status_check;
alter table facts add constraint facts_status_check check
  (status in ('observed', 'asserted', 'verified', 'derived', 'stale', 'conflicted', 'contradicted', 'unknown'));

alter table verifications drop constraint verifications_subject_kind_check;
alter table verifications add constraint verifications_subject_kind_check check
  (subject_kind in ('claim', 'fact', 'assertion', 'commitment'));

alter table conflicts add column left_claim_id text references claims (id);
alter table conflicts add column right_claim_id text references claims (id);
alter table conflicts add column resolved_claim_id text references claims (id);

alter table counterparties add column negotiation_state text not null default 'identified'
  check (negotiation_state in ('identified', 'contacted', 'negotiating', 'agreed', 'disputed', 'closed'));

alter table commitments add column counterparty_id text references counterparties (id);
alter table commitments add column resolution text not null default '';
alter table commitments drop constraint commitments_status_check;
alter table commitments add constraint commitments_status_check check
  (status in ('offered', 'conditional', 'active', 'discharged', 'fulfilled', 'breached', 'released', 'canceled'));
