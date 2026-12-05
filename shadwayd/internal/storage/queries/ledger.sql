-- InsertLedgerEntry appends one sealed entry. The (task_id, seq) primary key
-- keeps a task's chain gap-free and append-only; re-appending the same
-- operation is a no-op (not a second audit row) thanks to the
-- (task_id, operation_id) unique index.
-- name: InsertLedgerEntry :execrows
insert into ledger_entries
  (task_id, seq, org_id, mode, operation_id, kind, action, decision, observation, recovery, inference, retrieval, consequence, verification, rejection, inference_failure, loop, result_ref, at, prev_hash, hash)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21)
on conflict (task_id, operation_id) do nothing;

-- name: GetLedgerTail :one
select seq, hash from ledger_entries where task_id = $1 order by seq desc limit 1;

-- GetPreviousRunTail returns the last hash of the run before this task's run,
-- within the same mandate. It is how a resumed run's first entry links onto the
-- previous run's terminal hash, giving a mandate one continuous chain across its
-- separate execution runs.
-- name: GetPreviousRunTail :one
select le.hash
from ledger_entries le
join tasks prev_t on prev_t.task_id = le.task_id
join tasks cur_t on cur_t.mandate_id = prev_t.mandate_id and cur_t.run = prev_t.run + 1
where cur_t.task_id = $1
order by le.seq desc
limit 1;

-- name: ListLedgerByTask :many
select * from ledger_entries where task_id = $1 order by seq;

-- ListLedgerByMandate returns every entry across all of a mandate's runs, in the
-- order the chain was written (by run, then by seq within the run), so a caller
-- can verify the whole mandate as one chain.
-- name: ListLedgerByMandate :many
select le.*
from ledger_entries le
join tasks t on t.task_id = le.task_id
where t.mandate_id = $1
order by t.run, le.seq;

-- name: LedgerAccountingMatches :one
select (inference is not distinct from sqlc.narg(inference)::jsonb
 and verification is not distinct from sqlc.narg(verification)::jsonb)::boolean as matches
from ledger_entries where task_id = sqlc.arg(task_id) and operation_id = sqlc.arg(operation_id);
