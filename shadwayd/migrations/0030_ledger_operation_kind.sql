-- Ledger vocabulary: an action that opens a durable operation is its own kind.
--
-- 0028 split the audit into kinds that cannot lie about what happened. Durable
-- operations add one more distinction the chain must keep honest: placing a
-- browser run or a phone call is the OPENING of a long-lived process, not the
-- completion of an effect. Booking it as 'action.executed' would read, forever,
-- as "this action finished", the exact conflation 0028 set out to end.
--
-- 'operation.opened' names the placing action and carries a result_ref to the
-- operation handle; the operation's own outcome is attested later by its runtime
-- (a separate chain of records), never by rewriting this entry. The shape check
-- is NOT VALID for the same reason every 0028 check is: it constrains new writes
-- while grandfathering history exactly as it was hashed. It mirrors the
-- KindOperationOpened case in ledger.Entry.Validate, which runs on the write path.
alter table ledger_entries drop constraint ledger_entries_kind_check;
alter table ledger_entries add constraint ledger_entries_kind_check
  check (kind in (
    'action.executed', 'action.reconciled', 'inference.completed',
    'retrieval.searched', 'retrieval.fetched',
    'action.denied', 'action.rejected', 'inference.failed', 'loop.note',
    'operation.opened'
  ));

alter table ledger_entries add constraint ledger_entries_operation_opened_shape
  check (kind <> 'operation.opened' or (action->>'name' <> '' and result_ref is not null)) not valid;
