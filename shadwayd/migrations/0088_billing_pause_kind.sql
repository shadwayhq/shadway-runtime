-- ── mandates.pause_kind 'billing' ────────────────────────────────────────────
-- A live mandate whose organization runs out of credit or fails a payment
-- pauses at its next wake. Nobody chose that pause, so nobody should have to
-- undo it: once the account is paid up, the runtime resumes the mandate itself.
-- Marking the pause 'billing' when it happens is what lets the resume sweep
-- tell it apart from a pause a person asked for, which only a person lifts.
alter table mandates
  drop constraint mandates_pause_kind_check,
  add constraint mandates_pause_kind_check
    check (pause_kind in ('manual', 'system', 'billing'));

-- The resume sweep reads only billing-paused mandates, a handful at most.
create index mandates_billing_paused on mandates (org_id)
  where status = 'paused' and pause_kind = 'billing';
