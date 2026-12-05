-- Immutable native measurements; live inserts atomically enqueue export.
-- name: RecordUsage :exec
insert into usage_records (operation_id, org_id, mode, mandate_id, capability, action_class, units, at,
 source_operation_id, schema_version, meter, unit, dimensions, credential_owner, evidence_ref, interval_start, correction_of)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
on conflict (operation_id) do nothing;

-- name: SumUsageByMandate :one
select coalesce(sum(units), 0)::bigint from usage_records where mandate_id = $1 and meter = 'action_count';
