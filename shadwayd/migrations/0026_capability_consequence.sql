-- Consequence metadata on the pinned capability contract.
--
-- A capability revision already pins the effect, schemas, and safety semantics a
-- mandate acts under. It now also pins the action's consequence floor: how
-- consequential the action is beyond what the effect enum alone conveys, the
-- impact tags naming what it touches when it goes wrong, and the spend at or
-- above which its money movement is material. The runtime's ActionResolver reads
-- these from the pinned revision and stamps the assessed consequence onto every
-- action, which is what turns the requirements layer and the verifier from inert
-- into enforcing.
--
-- All three are part of the contract a mandate pins, so a change to any of them
-- appends a new revision (see builtInContractChanged) rather than mutating a
-- pinned one — a running mandate keeps the consequence policy it was created
-- with. Existing rows default to the empty/zero floor, under which the assessment
-- falls back to the effect, audience, and amount signals alone.
alter table capability_revisions
  add column consequence text not null default ''
    check (consequence in ('', 'none', 'low', 'moderate', 'high', 'critical'));
alter table capability_revisions
  add column impacts text[] not null default '{}';
alter table capability_revisions
  add column material_amount_minor bigint not null default 0
    check (material_amount_minor >= 0);
