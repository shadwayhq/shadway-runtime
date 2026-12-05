-- Phase 3 lands phone on the operation runtime. A phone_calls row keeps its
-- legacy operation_id (the deterministic execution key ClaimPhoneCall replays
-- against) untouched, and gains a nullable link to the operations row the new
-- runtime drives, mirroring browser_runs.root_operation_id from 0031. A phone
-- operation is event-mode: no runner leases it, so there is no legacy sweep to
-- filter, only the link the ingress tap and the parent's snapshot follow.
alter table phone_calls
  add column root_operation_id text references operations (id);
