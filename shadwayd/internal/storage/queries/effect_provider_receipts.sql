-- name: LockEffectProviderReceipt :one
select org_id,mode,action,state,provider_request_hash,provider_result_cipher
from effect_intents where operation_id=$1 for update;

-- name: ClaimEffectProviderReceipt :exec
update effect_intents set provider_request_hash=$2 where operation_id=$1 and provider_request_hash is null;

-- name: CompleteEffectProviderReceipt :execrows
update effect_intents set provider_result_cipher=$3
where operation_id=$1 and provider_request_hash=$2 and provider_result_cipher is null;
