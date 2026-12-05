-- effect_intents is the general "claim before you act" record that makes an
-- external effect safe to retry: an intent is admitted (claimed) before the
-- consequential call, marked executed after dispatch, and resolved once the
-- outcome is known. A pre-effect denial is recorded directly as abandoned with
-- its error_code, so the denial replays deterministically. Keyed by the stable
-- per-action operation id, so a replay reuses the intent instead of acting twice.

-- name: GetEffectIntent :one
select * from effect_intents where operation_id = $1;

-- InsertEffectIntent records a new intent — claimed for an admitted effect,
-- abandoned (with error_code) for a refused one. ON CONFLICT DO NOTHING makes a
-- concurrent insert of the same operation id a no-op; the caller re-reads the
-- surviving row, so exactly one admission decision stands.
-- name: InsertEffectIntent :one
insert into effect_intents (operation_id, org_id, mode, task_id, capability, action, state, error_code)
values ($1, $2, $3, $4, $5, $6, $7, $8)
on conflict (operation_id) do nothing
returning *;

-- CountOutstandingIntentsByAddon counts the claimed and executed intents for one
-- capability family in the current quota window. These are effects in flight —
-- authorized but not yet counted in usage_records — so the admission check adds
-- them to recorded usage to reserve quota and refuse an over-commit under
-- concurrency. The family is the namespace before the first dot, matching how
-- add-ons group capabilities.
-- name: CountOutstandingIntentsByAddon :one
select count(*)::bigint from effect_intents
where org_id = $1 and mode = $2
  and split_part(capability, '.', 1) = $3
  and state in ('claimed', 'executed')
  and created_at >= $4;

-- MarkEffectIntentExecuted records that the effect was dispatched. The outcome is
-- not yet known; a crash after this leaves the intent executed for the reconciler
-- to finalize under the same operation id.
-- name: MarkEffectIntentExecuted :one
update effect_intents set state = 'executed', updated_at = now()
where operation_id = $1
returning *;

-- MarkEffectIntentResolved settles an intent terminally with its outcome code
-- (empty on success). An executed intent must always reach this state — a
-- definitive provider failure resolves, it is never left executed forever.
-- name: MarkEffectIntentResolved :one
update effect_intents set state = 'resolved', error_code = $2, updated_at = now()
where operation_id = $1
returning *;

-- MarkEffectIntentAbandoned settles a claimed intent that never dispatched,
-- persisting why. Used when authorization succeeded but the effect was then
-- refused before dispatch.
-- name: MarkEffectIntentAbandoned :one
update effect_intents set state = 'abandoned', error_code = $2, updated_at = now()
where operation_id = $1
returning *;

-- RecordEffectDispatchTime preserves the first dispatch attempt's occurrence
-- instant. Provider-specific completion evidence may supply finer measurements.
-- name: RecordEffectDispatchTime :one
update effect_intents
set dispatched_at = coalesce(dispatched_at, sqlc.arg(dispatched_at)::timestamptz)
where operation_id = sqlc.arg(operation_id) and state in ('claimed', 'executed')
returning dispatched_at;
