-- Inference accounting in the ledger.
--
-- Every model call a task makes is now its own chain entry
-- (kind 'inference.completed'), carrying which model answered, through which
-- provider, and what it consumed — including calls whose output was discarded
-- as truncated, since the cost was incurred either way. The payload is one
-- jsonb column, null on every other kind, mirroring how observation and
-- recovery ride their own kinds. Existing rows are untouched: their kinds keep
-- verifying, and the hashed bytes of a nil inference are identical to before.
alter table ledger_entries drop constraint ledger_entries_kind_check;
alter table ledger_entries add constraint ledger_entries_kind_check
  check (kind in ('action.executed', 'action.reconciled', 'inference.completed'));
alter table ledger_entries add column inference jsonb;
