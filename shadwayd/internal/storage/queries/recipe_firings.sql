-- Recipe firings and their step journal.

-- name: InsertRecipeFiring :exec
insert into recipe_firings (
  operation_id, org_id, mode, capability_id, capability_revision_id, capability_name, inputs, graph
)
values ($1, $2, $3, $4, $5, $6, $7, $8)
on conflict (operation_id) do nothing;

-- name: GetRecipeFiring :one
select * from recipe_firings where operation_id = $1;

-- name: SetRecipeFiringOutputs :exec
update recipe_firings set outputs = $2 where operation_id = $1;

-- AppendRecipeFiringWritten adds one written record to the firing's echo list.
-- name: AppendRecipeFiringWritten :exec
update recipe_firings set written = written || jsonb_build_array(sqlc.arg(item)::jsonb)
where operation_id = sqlc.arg(operation_id);

-- name: InsertRecipeStep :exec
insert into recipe_firing_steps (operation_id, seq, node_id, scope, kind, output, error_code, effect_index)
values ($1, $2, $3, $4, $5, $6, $7, $8)
on conflict (operation_id, seq) do nothing;

-- name: ListRecipeSteps :many
select * from recipe_firing_steps where operation_id = $1 order by seq;

-- GetPinnedRecipeRevision resolves the revision of a named capability that a
-- task's mandate pinned: the one a recipe placed by that task must run.
-- name: GetPinnedRecipeRevision :one
select r.*, c.org_id as capability_org_id, c.mode as capability_mode, c.name as capability_name
from tasks t
join mandates m on m.id = t.mandate_id
join capability_revisions r on r.id = any(m.capability_revision_ids)
join capabilities c on c.id = r.capability_id
where t.task_id = $1 and c.name = $2
limit 1;
