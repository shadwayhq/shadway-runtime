-- name: GetModelPolicy :one
select org_id, default_model, allowed_models, customer_keys_only, updated_at
from model_policies where org_id=$1;

-- name: PutModelPolicy :one
insert into model_policies(org_id,default_model,allowed_models,customer_keys_only,updated_by,updated_at)
values ($1,$2,$3,$4,$5,now())
on conflict(org_id) do update set default_model=excluded.default_model,
 allowed_models=excluded.allowed_models,customer_keys_only=excluded.customer_keys_only,
 updated_by=excluded.updated_by,updated_at=now()
returning org_id, default_model, allowed_models, customer_keys_only, updated_at;
