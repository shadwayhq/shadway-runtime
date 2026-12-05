-- Bind a Sandbox plan to the verified owner's first activation. Plan revisions
-- retain the binding across paid changes; another organization owned by the same
-- human uses the same promotional clock and cumulative capability ceilings.
alter table plan_entitlements
 add column sandbox_owner_hash text,
 add column sandbox_activated_at timestamptz,
 add constraint sandbox_owner_anchor_pair check
  ((sandbox_owner_hash is null) = (sandbox_activated_at is null));

create index plan_entitlements_sandbox_owner on plan_entitlements
 (sandbox_owner_hash, effective_at) where sandbox_owner_hash is not null;
create index usage_records_sandbox_meter on usage_records (meter, at, org_id)
 where mode = 'live';
create index effect_intents_sandbox_pending on effect_intents (action, created_at, org_id)
 where mode = 'live' and state in ('claimed', 'executed');
