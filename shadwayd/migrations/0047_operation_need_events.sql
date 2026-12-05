-- Register the operation-need event types so the outbox can emit them. A live
-- operation raises a need (an approval a person must give, an input it must
-- collect) and later resolves it; the app learns of both through the event stream.
-- The type enum, this constraint, and the OpenAPI union move together.
alter table events drop constraint events_type_check;
alter table events add constraint events_type_check check (type in (
  'mandate.created', 'mandate.status_changed', 'mandate.progress',
  'mandate.amended', 'mandate.approval_requested',
  'capability.execution_started', 'capability.execution_completed',
  'capability.execution_failed', 'approval.resolved',
  'external_event.received', 'task_signal.received',
  'commitment.created', 'commitment.updated', 'evidence.created',
  'issue.opened', 'issue.state_changed', 'assertion.recorded',
  'operation.need_raised', 'operation.need_resolved'));
