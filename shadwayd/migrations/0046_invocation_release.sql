-- Controlled declassification of an invocation's result before it reaches a live
-- session's external counterparty.
--
-- An in-call lookup returns the user's private data (a calendar, an email thread, a
-- balance). The counterparty must not receive that data, only the minimal fact that
-- answers their question. These columns carry the inputs and outputs of that release
-- decision, and the companion table records every decision for audit.

-- use is the purpose the invocation serves: the question the live session must answer
-- for the counterparty and the bounded shape the answer must take. It is set at claim
-- time from the tool call, so the release gate knows what fact to derive rather than
-- releasing the underlying data.
alter table operation_invocations
  add column use jsonb;

-- released is the declassified fact cleared to cross to the counterparty, computed
-- once by whichever delivery path claims the invocation. Persisting it makes a
-- redelivery return the same fact instead of re-deriving it. Null means nothing was
-- released; release_reason says why (a block reason, or the tier that released).
alter table operation_invocations
  add column released jsonb,
  add column release_reason text;

-- release_decisions is the durable audit of every declassification: what crossed a
-- confidentiality boundary, to which sink, derived how, and what stayed behind. A
-- blocked decision is recorded too, so a refusal to release is as auditable as a
-- release. It is append-only; the runtime never rewrites a past decision.
create table release_decisions (
  id            text primary key,
  org_id        text not null,
  task_id       text,
  operation_id  text,
  invocation_id text,
  capability    text,
  sink          text not null,
  destination   text,
  purpose       text,
  question      text,
  expect        text,
  source_labels jsonb,
  outcome       text not null,
  tier          text,
  reason        text,
  fact          jsonb,
  created_at    timestamptz not null default now()
);

-- The common audit query is "what did this invocation release", so index it.
create index release_decisions_invocation_idx
  on release_decisions (invocation_id, created_at);
