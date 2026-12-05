-- name: GetActiveAppVersion :one
select app_version from active_app_version where id = 1;

-- name: SetActiveAppVersion :exec
insert into active_app_version (id, app_version, activated_at) values (1, $1, now())
on conflict (id) do update set app_version = excluded.app_version, activated_at = now();
