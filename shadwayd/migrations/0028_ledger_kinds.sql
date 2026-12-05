-- Ledger honesty: a kind must never lie about what happened.
--
-- Before this, a denied action, a rejected proposal, a failed model call, and
-- the loop's own control notes were all written as (or defaulted to)
-- 'action.executed'. The audit could not tell "sent" from "blocked". This splits
-- them into their own kinds, each with a typed payload, and drops the column
-- default that silently booked a kindless insert as an execution.
--
-- The new payload columns (rejection, inference_failure, loop) are null on every
-- prior row and on every kind that does not carry them, so the hashed bytes of
-- existing entries are unchanged and every prior chain keeps verifying.
--
-- The per-kind shape checks are added NOT VALID on purpose. Real historical rows
-- predate this vocabulary — kindless loop notes that the old storage default
-- materialized as 'action.executed' with an empty action name, and a handful of
-- 'inference.completed' notes written without usage. Validating those retroactively
-- would fail the migration and, worse, contradict the append-only rule by implying
-- they should be rewritten. NOT VALID constrains every new write while grandfathering
-- the history exactly as it was hashed. This mirrors ledger.Entry.Validate, which
-- runs only on the write path for the same reason.
alter table ledger_entries drop constraint ledger_entries_kind_check;
alter table ledger_entries alter column kind drop default;
alter table ledger_entries add constraint ledger_entries_kind_check
  check (kind in (
    'action.executed', 'action.reconciled', 'inference.completed',
    'retrieval.searched', 'retrieval.fetched',
    'action.denied', 'action.rejected', 'inference.failed', 'loop.note'
  ));

alter table ledger_entries add column rejection jsonb;
alter table ledger_entries add column inference_failure jsonb;
alter table ledger_entries add column loop jsonb;

alter table ledger_entries add constraint ledger_entries_executed_shape
  check (kind <> 'action.executed' or action->>'name' <> '') not valid;
alter table ledger_entries add constraint ledger_entries_denied_shape
  check (kind <> 'action.denied' or (action->>'name' <> '' and result_ref is null)) not valid;
alter table ledger_entries add constraint ledger_entries_rejected_shape
  check (kind <> 'action.rejected' or (rejection is not null and rejection->>'reason' <> '')) not valid;
alter table ledger_entries add constraint ledger_entries_reconciled_shape
  check (kind <> 'action.reconciled' or observation is not null) not valid;
alter table ledger_entries add constraint ledger_entries_inference_shape
  check (kind <> 'inference.completed' or inference is not null) not valid;
alter table ledger_entries add constraint ledger_entries_inference_failed_shape
  check (kind <> 'inference.failed' or inference_failure is not null) not valid;
alter table ledger_entries add constraint ledger_entries_loop_shape
  check (kind <> 'loop.note' or (loop is not null and loop->>'code' <> '')) not valid;
alter table ledger_entries add constraint ledger_entries_retrieval_shape
  check (kind not in ('retrieval.searched', 'retrieval.fetched') or retrieval is not null) not valid;
