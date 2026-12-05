-- The facts read model. A fact is one thing a mandate believes about the world,
-- by key, with an epistemic status and its provenance. Facts are written by the
-- runtime as it works, never through the public API, so only reads live here.
-- A superseded fact points at the one that replaced it; the current truth table
-- is the set of facts that nothing has superseded.

-- name: GetFact :one
select * from facts where id = $1 and org_id = $2 and mode = $3;

-- ListMandateFacts returns a mandate's CURRENT beliefs — the facts nothing has
-- superseded — newest first, resuming strictly after the (created_at, id) cursor
-- when set. Superseded facts are history, not part of the truth table.
-- name: ListMandateFacts :many
select * from facts
where org_id = $1 and mode = $2 and mandate_id = $3 and superseded_by is null
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $4;
