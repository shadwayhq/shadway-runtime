-- A notification key is the deterministic identity of the workflow step that
-- requested an approval. Keeping it after resolution prevents a crash-replayed
-- notifier from opening a second approval for the same action.
alter table approvals add column notification_key text;
update approvals set notification_key = 'legacy:' || id where notification_key is null;
alter table approvals alter column notification_key set not null;
create unique index approvals_notification_key_idx on approvals (notification_key);

-- Resolution and durable wake delivery are separate fault domains. This marker
-- lets reconciliation distinguish an answer that still needs to be delivered
-- from one whose idempotent DBOS send completed.
alter table approvals add column wake_delivered_at timestamptz;

-- The digest binds a decision to the full original workflow action, while the
-- public action may redact non-public values. A modified row cannot authorize a
-- substituted action because the waiting workflow recomputes this value.
alter table approvals add column action_digest text;
update approvals set action_digest = 'legacy:' || id where action_digest is null;
alter table approvals alter column action_digest set not null;
