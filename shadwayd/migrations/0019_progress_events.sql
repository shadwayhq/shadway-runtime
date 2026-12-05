-- Progress narration: the mandate.progress event type.
--
-- A model's progress note ("checked your insurance network; calling the six
-- offices that take it") changes what a person should see without changing
-- the mandate's status. Announcing it as mandate.status_changed would be a
-- lie about the status; it gets its own public type carrying the mandate view.
alter table events drop constraint events_type_check;
alter table events add constraint events_type_check check (type in (
  'mandate.created', 'mandate.status_changed', 'mandate.progress', 'mandate.amended',
  'mandate.approval_requested', 'capability.execution_started',
  'capability.execution_completed', 'capability.execution_failed',
  'approval.resolved', 'external_event.received', 'task_signal.received',
  'commitment.created', 'commitment.updated', 'evidence.created'));
