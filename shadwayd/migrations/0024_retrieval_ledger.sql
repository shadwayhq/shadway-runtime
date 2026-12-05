-- Retrieval accounting in the ledger.
--
-- The evidence resolver's searches and fetches are now their own chain entries
-- (kinds 'retrieval.searched' and 'retrieval.fetched'), each carrying the
-- account of one request against a source: the instance, the gateway ruling,
-- query and ref hashes, candidate counts, the artifact a fetch produced, and
-- the cost — never the titles or snippets a source returned, which live only in
-- per-wake staging. The payload is one jsonb column, null on every other kind,
-- exactly like inference, observation, and recovery. Existing rows are
-- untouched: their kinds keep verifying, and the hashed bytes of a nil
-- retrieval are identical to before this column existed.
alter table ledger_entries drop constraint ledger_entries_kind_check;
alter table ledger_entries add constraint ledger_entries_kind_check
  check (kind in (
    'action.executed', 'action.reconciled', 'inference.completed',
    'retrieval.searched', 'retrieval.fetched'
  ));
alter table ledger_entries add column retrieval jsonb;
