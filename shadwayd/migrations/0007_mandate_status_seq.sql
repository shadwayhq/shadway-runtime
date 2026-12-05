-- A per-mandate monotonic counter of status changes.
--
-- The runtime adapter's WakeObserver projects the loop's lifecycle into the
-- mandate's public status and emits one mandate.status_changed event per move.
-- That event needs a dedupe key that is unique per transition yet stable under
-- the runtime's at-least-once step retries — and a long-lived mandate legitimately
-- oscillates working → waiting_external → working, so the target status alone is
-- not unique. This counter supplies the missing ordinal: every status write bumps
-- it, and the event's dedupe key carries the value, so two genuine transitions to
-- the same status get distinct keys while a replayed transition reuses its own.
alter table mandates
  add column status_seq bigint not null default 0;
