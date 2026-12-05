-- Retell keeps its own copy of every call (recording, transcript, analysis) for
-- the agent's retention, whatever Shadway keeps. A call that ended without the
-- person's agreement to record, or that carried a protected value, has that
-- copy deleted. vendor_deleted_at marks it done; vendor_delete_next_at leases a
-- pending delete so two workers don't send it at once and a failure retries.
alter table phone_calls
  add column vendor_deleted_at timestamptz,
  add column vendor_delete_next_at timestamptz;

create index phone_calls_vendor_delete_due_idx on phone_calls (ended_at)
  where vendor_deleted_at is null and provider_call_id <> '' and ended_at is not null;
