-- Phase 4E: a commitment gated mid-call is claimed once per Retell tool call. The
-- custom-function webhook can be redelivered (an interrupted request still lands),
-- so the effect it records is deduped by the tool-call id. A redelivery returns the
-- verdict already recorded rather than gating the commitment a second time.
alter table operation_effects add column idempotency_key text;

create unique index operation_effects_idem_idx on operation_effects (operation_id, idempotency_key)
  where idempotency_key is not null;
