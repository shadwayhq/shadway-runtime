-- A protected browser fill is a governed child operation, distinct from the
-- parent browser run and from an ordinary model-authored action. The entry
-- contains aliases and authorization references only; plaintext is prohibited
-- by the durable leak guard before insertion.
alter table ledger_entries drop constraint ledger_entries_kind_check;
alter table ledger_entries add constraint ledger_entries_kind_check
  check (kind in (
    'action.executed', 'action.disclosed', 'action.reconciled',
    'inference.completed', 'retrieval.searched', 'retrieval.fetched',
    'action.denied', 'action.rejected', 'inference.failed', 'loop.note'
  ));

alter table ledger_entries add constraint ledger_entries_disclosed_shape
  check (kind <> 'action.disclosed' or action->>'name' <> '') not valid;
