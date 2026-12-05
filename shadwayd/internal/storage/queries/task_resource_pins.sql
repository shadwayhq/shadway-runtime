-- task_resource_pins fixes which managed resource a task uses for a capability,
-- so every wake of a running mandate resolves to the same sender or mailbox even
-- as newer resources provision. The first execution selects and pins; later ones
-- read the pin. Reassignment is an explicit operator act, never implicit.

-- name: GetTaskResourcePin :one
select * from task_resource_pins where task_id = $1 and capability = $2;

-- PutTaskResourcePin pins the resource on first selection. Insert-once: two loads
-- racing to pin converge on the row that landed first, so a task can never end up
-- with two resources for one capability.
-- name: PutTaskResourcePin :one
insert into task_resource_pins (task_id, capability, resource_id)
values ($1, $2, $3)
on conflict (task_id, capability) do update set task_id = task_resource_pins.task_id
returning *;
