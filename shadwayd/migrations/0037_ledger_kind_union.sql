-- Reunite the two ledger vocabularies that grew on separate branches.
--
-- Durable operations added 'operation.opened' in 0030_ledger_operation_kind.
-- Protected data added 'action.disclosed' in 0034_ledger_action_disclosed. Each
-- migration rewrites the whole kind check rather than amending it, and lexical
-- order puts 0034 last, so applying both in sequence leaves a constraint that
-- knows about 'action.disclosed' and has silently dropped 'operation.opened'.
--
-- Nothing catches that at migration time: the ALTER succeeds on any table whose
-- existing rows happen to satisfy the narrower list, and the damage only appears
-- later, when the operation runtime writes its first 'operation.opened' entry
-- and the insert is rejected. This migration states the union explicitly so the
-- final constraint is the same regardless of the order the two branches landed.
--
-- The two shape checks from those migrations are untouched: they are independent
-- of each other and both still hold.
alter table ledger_entries drop constraint ledger_entries_kind_check;
alter table ledger_entries add constraint ledger_entries_kind_check
  check (kind in (
    'action.executed', 'action.disclosed', 'action.reconciled',
    'inference.completed', 'retrieval.searched', 'retrieval.fetched',
    'action.denied', 'action.rejected', 'inference.failed', 'loop.note',
    'operation.opened'
  ));
