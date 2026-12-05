-- Decisions: a structured question a job asks a person while it keeps working.
--
-- A decision is an approvals row so routing, escalation, notification
-- preferences, the digest and the event stream apply to it unchanged. kind
-- tells the three requests apart without parsing metadata:
--   action   a paused action waiting for yes or no (the original approval)
--   input    a paused run waiting for a value (request_input)
--   decision a question with choices; the job is not paused
--
-- prompt is the question as asked (headline, why, facts, choices, next) and
-- answer is what the person chose, from which channel. The run is never
-- parked on a decision, so its resume_topic is the decision's own correlation
-- key, which keeps approvals_one_pending_per_topic meaning one open request per
-- key; the wake goes to the task's await topic instead.
alter table approvals add column kind text not null default 'action'
  check (kind in ('action', 'input', 'decision'));
update approvals set kind = 'input' where action->>'capability' = 'input.provide';

alter table approvals add column prompt jsonb
  check (prompt is null or jsonb_typeof(prompt) = 'object');
alter table approvals add column answer jsonb
  check (answer is null or jsonb_typeof(answer) = 'object');
alter table approvals add constraint approvals_decision_prompt
  check (kind <> 'decision' or prompt is not null);
alter table approvals add constraint approvals_decision_answer
  check (answer is null or kind = 'decision');

-- Needs you lists and counts the open requests of a workspace, newest first.
-- The partial index keeps both proportional to what is open, not to history.
create index approvals_pending_idx on approvals (org_id, mode, requested_at desc, id)
  where status = 'pending';
-- A job's own open decisions: the loop's cap and the cancel on finish.
create index approvals_open_decisions_idx on approvals (mandate_id)
  where status = 'pending' and kind = 'decision';
