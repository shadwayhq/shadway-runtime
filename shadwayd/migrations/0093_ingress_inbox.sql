-- Acknowledge a provider webhook as soon as it is verified and durably held,
-- and route it afterwards.
--
-- Routing a delivery (dedupe claim, correlation, recording, waking a run) is
-- several writes and, under a burst, queues behind every other delivery. The
-- vendor only needs to know we have it. The edge now verifies the signature,
-- inserts the translated event here, and answers 200; a worker drains the
-- inbox through the same ingress pipeline as before, so dedupe, correlation
-- and wake semantics are unchanged. A delivery the vendor retries while its
-- first copy is still here is absorbed by the unique key; one retried after
-- it was routed is absorbed by the pipeline's own dedupe.
--
-- Rows are leased (lease_token, lease_expires_at) rather than held in a
-- transaction, because routing one event spans several transactions and runs
-- in parallel. A worker that dies mid-route leaves its lease to expire and
-- another worker routes the event again, which the pipeline's dedupe lease
-- already makes safe.
create table ingress_inbox (
  id                bigint      generated always as identity primary key,
  provider          text        not null check (length(provider) between 1 and 64),
  provider_event_id text        not null check (length(provider_event_id) between 1 and 512),
  -- The verified, translated event (ingress.RawEvent) as JSON. Never the raw
  -- signed body: the signature was checked at the edge and is not kept.
  event             jsonb       not null,
  attempts          integer     not null default 0 check (attempts >= 0),
  next_attempt_at   timestamptz not null default now(),
  lease_token       text,
  lease_expires_at  timestamptz,
  last_error        text,
  created_at        timestamptz not null default now(),
  unique (provider, provider_event_id)
);
create index ingress_inbox_due_idx on ingress_inbox (next_attempt_at);

create function ingress_inbox_ready_notify() returns trigger as $$
begin
  perform pg_notify('ingress_inbox_ready', '');
  return null;
end;
$$ language plpgsql;

-- Statement-level: a batch insert wakes workers once.
create trigger ingress_inbox_ready_notify
  after insert on ingress_inbox
  for each statement execute function ingress_inbox_ready_notify();
