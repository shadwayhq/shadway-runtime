-- The epistemic layer's canonical home. Issues are the questions a case is
-- working to answer; information needs are what it must learn to answer them;
-- assertions are what it currently believes, each carrying a runtime-computed
-- epistemic status relative to its claim class. These are the durable record
-- behind the bounded working set an agent carries in its state.
--
-- The load-bearing rule is the same one the rest of the semantic layer keeps:
-- a status is never something a party (or the model) declares. The model links
-- an assertion to its evidence; the runtime computes whether that evidence,
-- relative to the claim's class, makes the claim established, corroborated,
-- disputed, and so on. So epistemic_status is a runtime output written beside
-- the model's links, never a claim the model gets to make.

-- ── issues ───────────────────────────────────────────────────────────────────
-- A question the case is working to answer, and where it stands in the
-- back-and-forth. The state advances only forward (open → awaiting_response →
-- response_received → answered → resolved); moot is a terminal off-ramp for a
-- question the case no longer needs answered. asked_of is the counterparty the
-- question was put to; asked/answered_evidence_id are the messages that asked
-- and answered it. State is mutable, so this table is NOT append-only.
create table issues (
  id                   text        primary key check (id ~ '^iss_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id               text        not null references organizations (id),
  mode                 text        not null check (mode in ('live', 'test')),
  mandate_id           text        not null references mandates (id),
  task_id              text        references tasks (task_id),
  question             text        not null check (length(question) between 1 and 4000),
  class                text        not null default '' check (class in (
                         '', 'contractual_term', 'legal_requirement', 'institution_policy',
                         'account_state', 'statement_by_party', 'event_occurred',
                         'user_circumstance', 'internal_decision')),
  state                text        not null default 'open' check (state in (
                         'open', 'awaiting_response', 'response_received', 'answered', 'resolved', 'moot')),
  asked_of             text        references counterparties (id),
  asked_evidence_id    text        references evidence (id),
  answered_evidence_id text        references evidence (id),
  created_at           timestamptz not null default now(),
  updated_at           timestamptz not null default now()
);
create index issues_mandate_idx on issues (mandate_id, created_at desc);
create index issues_task_idx on issues (task_id) where task_id is not null;

-- ── information_needs ─────────────────────────────────────────────────────────
-- One thing the case must learn to move an issue forward. required_classes and
-- domains constrain which sources can answer it, so the router never sends a
-- need to a source that cannot possibly satisfy it. disconfirming marks a need
-- whose point is to look for evidence AGAINST a current belief — the resolver
-- must not declare a case sufficient while a disconfirming need is unattempted.
-- status and rounds are updated as the resolver runs, so this is not append-only.
create table information_needs (
  id               text        primary key check (id ~ '^ned_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id           text        not null references organizations (id),
  mode             text        not null check (mode in ('live', 'test')),
  mandate_id       text        not null references mandates (id),
  task_id          text        references tasks (task_id),
  issue_id         text        references issues (id),
  question         text        not null check (length(question) between 1 and 4000),
  required_classes text[]      not null default '{}',
  domains          text[]      not null default '{}',
  disconfirming    boolean     not null default false,
  status           text        not null default 'open' check (status in (
                     'open', 'satisfied', 'unsatisfiable_this_wake', 'unsatisfiable')),
  rounds           integer     not null default 0 check (rounds >= 0),
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now()
);
create index information_needs_mandate_idx on information_needs (mandate_id, status);
create index information_needs_issue_idx on information_needs (issue_id) where issue_id is not null;

-- ── assertions: the epistemic columns ────────────────────────────────────────
-- The 0004 assertions table recorded a claim and its evidence_ids with an
-- open/verified/refuted status. The epistemic layer needs more: which claim
-- class the assertion makes (the axis authority is judged against), the
-- runtime-computed epistemic_status, the evidence that CONTRADICTS it (0004's
-- evidence_ids is the supporting set), the issue it bears on, and the security
-- label it inherits from its supporting evidence so anything relying on the
-- assertion carries the strictest confidentiality of what backs it.
--
-- The legacy status column is left as is for existing readers; epistemic_status
-- is the new, richer verdict and defaults to unsupported (no evidence linked
-- yet) rather than to any believed state.
alter table assertions
  add column class text not null default '' check (class in (
        '', 'contractual_term', 'legal_requirement', 'institution_policy',
        'account_state', 'statement_by_party', 'event_occurred',
        'user_circumstance', 'internal_decision')),
  add column epistemic_status text not null default 'unsupported' check (epistemic_status in (
        'established', 'corroborated', 'plausible', 'uncertain',
        'disputed', 'contradicted', 'unsupported', 'stale')),
  add column contradicts_evidence_ids text[] not null default '{}',
  add column issue_id text references issues (id),
  add column task_id text references tasks (task_id),
  add column confidentiality text not null default 'private' check (confidentiality in (
        'public', 'private', 'restricted')),
  add column readers text[] not null default '{}';
create index assertions_issue_idx on assertions (issue_id) where issue_id is not null;

-- ── events: the epistemic lifecycle ──────────────────────────────────────────
-- Three new event types make the case's progress observable to a control plane:
-- an issue being opened, an issue changing state (the wrong-issue detector fires
-- here — a reply that lands at response_received rather than answered), and an
-- assertion being recorded with its computed status.
alter table events drop constraint events_type_check;
alter table events add constraint events_type_check check (type in (
  'mandate.created', 'mandate.status_changed', 'mandate.progress',
  'mandate.amended', 'mandate.approval_requested',
  'capability.execution_started', 'capability.execution_completed',
  'capability.execution_failed', 'approval.resolved',
  'external_event.received', 'task_signal.received',
  'commitment.created', 'commitment.updated', 'evidence.created',
  'issue.opened', 'issue.state_changed', 'assertion.recorded'));
