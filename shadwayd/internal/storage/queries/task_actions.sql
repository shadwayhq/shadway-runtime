-- The actions a job has found, and the workspace actions it may find.

-- AddTaskAction records an action a job added, at the contract version it
-- chose. Adding one it already has changes nothing.
-- name: AddTaskAction :exec
insert into task_actions (task_id, org_id, mode, capability_id, name, contract_version)
values ($1, $2, $3, $4, $5, $6)
on conflict (task_id, capability_id) do nothing;

-- AdoptTaskContract moves a job to a newer contract of an action it has.
-- name: AdoptTaskContract :execrows
update task_actions set contract_version = sqlc.arg(contract_version), adopted_at = sqlc.arg(adopted_at)
where task_id = sqlc.arg(task_id) and capability_id = sqlc.arg(capability_id) and contract_version < sqlc.arg(contract_version);

-- ListTaskActionImplementations resolves each action a job has to the
-- revision it runs: the newest implementation of its contract whose apps are
-- all within the job's reach (the mandate's authority projection; the effect
-- guard enforces the signed reach on every change regardless). An action with
-- no such implementation is left out.
-- name: ListTaskActionImplementations :many
select ta.name, sqlc.embed(cr)
from task_actions ta
  join tasks t on t.task_id = ta.task_id
  join mandates m on m.id = t.mandate_id
  join mandate_authority_versions av on av.mandate_id = m.id and av.version = m.authority_version
  join capabilities c on c.id = ta.capability_id and c.status <> 'archived'
  join capability_revisions cr on cr.id = (
    select x.id from capability_revisions x
    where x.capability_id = ta.capability_id and x.contract_version = ta.contract_version
      and (av.authority->'reach' is null
        or x.apps <@ array(select jsonb_array_elements_text(av.authority->'reach'->'apps')))
    order by x.implementation_version desc
    limit 1
  )
where ta.task_id = $1
order by ta.name;

-- ListActionCandidates lists the workspace's published actions with a
-- contract, each at its current revision, for a job looking for one.
-- name: ListActionCandidates :many
select c.name, sqlc.embed(r)
from capabilities c
  join capability_revisions r on r.capability_id = c.id and r.revision = c.current_revision
where c.org_id = $1 and c.mode = $2 and not c.built_in and c.status <> 'archived'
  and r.kind = 'action' and r.contract_version is not null
order by c.name
limit 1000;

-- SearchActionCandidates is ListActionCandidates narrowed to the actions
-- whose name or description best match a query, for a workspace with too
-- many actions to rank them all.
-- name: SearchActionCandidates :many
select c.name, sqlc.embed(r)
from capabilities c
  join capability_revisions r on r.capability_id = c.id and r.revision = c.current_revision
where c.org_id = $1 and c.mode = $2 and not c.built_in and c.status <> 'archived'
  and r.kind = 'action' and r.contract_version is not null
order by ts_rank(
  to_tsvector('english', replace(replace(c.name, '.', ' '), '_', ' ') || ' ' || r.description),
  plainto_tsquery('english', sqlc.arg(query))
) desc, c.name
limit sqlc.arg(page_limit);

-- ActionReliability is how often each action's recent firings finished,
-- for breaking ties between equally good matches.
-- name: ActionReliability :many
select f.capability_id,
  count(*) filter (where o.status = 'completed')::integer as completed,
  count(*)::integer as finished
from recipe_firings f
  join operations o on o.id = f.operation_id
where f.org_id = $1 and f.capability_id = any(sqlc.arg(capability_ids)::text[])
  and o.status in ('completed', 'failed', 'indeterminate')
  and f.created_at > now() - interval '90 days'
group by f.capability_id;

-- UsedTaskRevision is the revision a job last ran of an action, locked so two
-- runs racing announce a new version once.
-- name: UsedTaskRevision :one
select used_revision from task_actions
where task_id = $1 and capability_id = $2
for update;

-- SetUsedTaskRevision records the revision a job ran of an action.
-- name: SetUsedTaskRevision :exec
update task_actions set used_revision = $3 where task_id = $1 and capability_id = $2;
