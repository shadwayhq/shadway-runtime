-- name: LockBillingCommand :exec
select pg_advisory_xact_lock(hashtextextended('billing-command:' || sqlc.arg(id)::text,0));

-- name: InsertBillingCommand :execrows
insert into billing_commands (id,org_id,kind,request_hash,request)
values ($1,$2,$3,$4,$5) on conflict (id) do nothing;

-- name: GetBillingCommand :one
select * from billing_commands where id=$1;

-- name: CompleteLocalBillingCommand :exec
update billing_commands set state='succeeded',result=$2,completed_at=now()
where id=$1 and state='pending' and kind='sandbox_activation';
