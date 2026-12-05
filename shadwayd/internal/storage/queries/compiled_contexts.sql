-- InsertCompiledContext records what one planning wake was shown. The id is
-- the loop's deterministic context identity, so an at-least-once recording
-- step that re-runs after a crash is a no-op rather than a second row.
-- name: InsertCompiledContext :exec
insert into compiled_contexts (id, task_id, wake, trigger, prompt, at)
values ($1, $2, $3, $4, $5, $6)
on conflict (id) do nothing;

-- name: ListCompiledContextsByTask :many
select * from compiled_contexts where task_id = $1 order by wake, at, id;

-- ListCompiledContextsByMandate returns every recorded prompt across all of a
-- mandate's runs, in the order the loop saw them.
-- name: ListCompiledContextsByMandate :many
select cc.*
from compiled_contexts cc
join tasks t on t.task_id = cc.task_id
where t.mandate_id = $1
order by t.run, cc.wake, cc.at, cc.id;
