-- name: ClaimSMSSend :execrows
insert into sms_send_intents(idempotency_key, org_id, mode, request_hash)
values ($1, $2, $3, $4) on conflict(idempotency_key) do nothing;

-- name: GetSMSSend :one
select * from sms_send_intents where idempotency_key = $1;

-- name: CompleteSMSSend :execrows
update sms_send_intents set result = $4, completed_at = now()
where idempotency_key = $1 and org_id = $2 and mode = $3 and result is null;

-- name: ObserveSMSSend :execrows
update sms_send_intents set observation = $4, observed_at = now()
where idempotency_key = $1 and org_id = $2 and mode = $3
 and result is null and observation is null;

-- name: OwnsSMSMessage :one
select exists (
 select 1 from sms_send_intents where org_id=$1 and mode=$2
 and result->>'ok'='true' and result->'output'->>'message_id'=sqlc.arg(message_id)::text
);
