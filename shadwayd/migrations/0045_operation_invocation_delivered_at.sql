-- Live delivery of an invocation's result into the call that spawned it.
--
-- A completed in-call action reaches the agent one of two ways: the synchronous
-- function response, when the action settled inside the ingress budget, or a later
-- push into the live call, when it did not. Exactly one of those may deliver a given
-- invocation's result, or the agent would hear it twice.
--
-- delivered_at is the single claim that arbitrates the two paths. Whoever sets it
-- first (the ingress handler about to return the data, or the delivery command about
-- to inject it) owns the delivery; the other sees it non-null and stands down. It is
-- write-once: a compare-and-set from null, never cleared.
alter table operation_invocations
  add column delivered_at timestamptz;

-- The recovery scan for a terminal invocation whose delivery was never claimed reads
-- this partial index, so it stays cheap as delivered rows accumulate.
create index operation_invocations_undelivered_idx
  on operation_invocations (finished_at)
  where delivered_at is null and finished_at is not null;
