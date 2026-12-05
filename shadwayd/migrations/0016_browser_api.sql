-- Browser public surface: the task_signal.received event type.
--
-- A browser run completing is a Shadway-owned runtime component finishing work
-- for its task — not the outside world delivering an occurrence — so it must
-- not masquerade as external_event.received in a mandate's history. Runtime
-- signals get their own public type; the browser_runs table (0015) is already
-- the durable occurrence record, so no separate occurrence table exists.
alter table events drop constraint events_type_check;
alter table events add constraint events_type_check check (type in (
  'mandate.created', 'mandate.status_changed', 'mandate.amended',
  'mandate.approval_requested', 'capability.execution_started',
  'capability.execution_completed', 'capability.execution_failed',
  'approval.resolved', 'external_event.received', 'task_signal.received',
  'commitment.created', 'commitment.updated', 'evidence.created'));
