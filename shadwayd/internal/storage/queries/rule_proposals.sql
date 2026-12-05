-- name: InsertRuleProposal :one
-- A retried reply proposes the same rule again; the first row stands.
insert into rule_proposals (id, org_id, mode, thread_id, message_id, proposed_by, sentence, rule, reading, note)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
on conflict (id) do update set id = excluded.id
returning *;

-- name: GetRuleProposal :one
select * from rule_proposals where id = $1 and org_id = $2 and mode = $3;

-- name: ListThreadRuleProposals :many
select * from rule_proposals where thread_id = $1 order by created_at;

-- name: ListRequestedRuleProposals :many
select * from rule_proposals
where org_id = $1 and mode = $2 and status = 'requested'
order by created_at desc, id desc
limit $3;

-- name: SettleRuleProposal :one
-- Moves a proposal on only from a state that allows it, so two people
-- deciding at once leave one outcome.
update rule_proposals
set status = sqlc.arg(status), rule_id = sqlc.narg(rule_id), decided_by = sqlc.arg(decided_by),
    decided_at = sqlc.arg(at), updated_at = sqlc.arg(at)
where id = sqlc.arg(id) and org_id = sqlc.arg(org_id) and mode = sqlc.arg(mode)
  and status = any(sqlc.arg(from_statuses)::text[])
returning *;
