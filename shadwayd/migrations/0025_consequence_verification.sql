-- Consequence and verification accounting in the ledger.
--
-- A high-consequence action now records two more facts on its execution entry:
-- the runtime's consequence assessment (how much was at stake and why) and the
-- adversarial verifier's ruling, when one ran. Both ride the existing
-- 'action.executed' kind beside the entry's action and decision — they are not
-- new attestations, they are more of the same attestation — so the kind check
-- is unchanged. Each is one jsonb column, null on every other kind and on
-- legacy executions with no epistemic layer, exactly like inference, retrieval,
-- observation, and recovery. Existing rows are untouched: the hashed bytes of a
-- nil consequence or verification are identical to before these columns
-- existed, so every prior chain keeps verifying.
alter table ledger_entries add column consequence jsonb;
alter table ledger_entries add column verification jsonb;
