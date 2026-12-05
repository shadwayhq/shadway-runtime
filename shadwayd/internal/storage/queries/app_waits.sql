-- name: UpsertAppWait :exec
insert into app_waits (operation_id, org_id, mode, connector_id, kind)
values (@operation_id, @org_id, @mode, @connector_id, @kind)
on conflict (operation_id) do update set connector_id = excluded.connector_id, kind = excluded.kind;

-- name: TakeAppWaits :many
-- Removes and returns the operations waiting on an app.
delete from app_waits where org_id = @org_id and mode = @mode and connector_id = @connector_id
returning operation_id;

-- name: ListAppWaits :many
select w.operation_id, w.connector_id, w.kind, w.created_at, o.task_id, o.status
from app_waits w join operations o on o.id = w.operation_id
where w.org_id = @org_id and w.mode = @mode
order by w.created_at, w.operation_id;
