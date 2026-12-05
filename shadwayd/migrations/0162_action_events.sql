-- A job's feed says when it made an action and which version of an action it
-- runs: "Made an action" and "Using version 8". used_revision is the revision
-- a job last ran of each action it has, so a newer implementation picked up
-- between calls is announced once, when it is first run.
alter table task_actions add column used_revision int check (used_revision >= 1);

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
  'operation.need_raised', 'operation.need_resolved',
  'action.made', 'action.used'));
