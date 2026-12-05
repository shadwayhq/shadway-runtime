-- name: AdmissionDatabaseTime :one
-- Called after locks: transaction-start time can predate an expiry or reset.
select clock_timestamp()::timestamptz;

-- name: AdmitRequestWindow :execrows
insert into admission_request_windows (org_id,window_kind,window_start,requests)
values (sqlc.arg(org_id),sqlc.arg(window_kind),sqlc.arg(window_start),1)
on conflict (org_id,window_kind) do update
set window_start=excluded.window_start,
 requests=case when admission_request_windows.window_start<excluded.window_start then 1 else admission_request_windows.requests+1 end
where admission_request_windows.window_start<excluded.window_start
 or (admission_request_windows.window_start=excluded.window_start and admission_request_windows.requests<sqlc.arg(request_limit)::bigint);
