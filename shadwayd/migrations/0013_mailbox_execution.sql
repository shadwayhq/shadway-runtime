-- Mailbox execution: the storage the Composio-backed mailbox provider needs to
-- run mailbox.send and mailbox.reply, completing the email slice in both
-- directions. The read path (mailbox.read_thread) already shipped; this adds the
-- durable send record that gives the two write actions their idempotency,
-- crash-recovery, and reply-bridge correlation.

-- ── mailbox_messages ─────────────────────────────────────────────────────────
-- The mailbox provider's two-phase send record: one row per non-idempotent send
-- or reply, keyed by the loop's idempotency key, written 'attempting' before the
-- backend is asked to send and promoted to 'sent' or 'rejected' once a receipt
-- or a definitive refusal is in hand. A replay finds the promoted row and returns
-- its recorded outcome; a row still 'attempting' is the crash window the channel
-- probes (never auto-resends) through the backend's own search.
--
-- Unlike email_messages, this table stores no body: the mailbox backend offers no
-- idempotency key, so the channel never reconstructs and re-POSTs a payload — it
-- recovers by searching sent mail for the landed message. Nothing model-authored
-- rests here beyond the recipients and subject the recovery probe needs, so there
-- is no sealed-body column to carry.
--
-- thread_id is the conversation identity: known before dispatch for a reply, set
-- from the receipt for a send. On promotion to 'sent' the binding writes a
-- ('mailbox', 'thread:<thread_id>') correlation so an inbound reply on that
-- conversation wakes the sending task — the same-provider counterpart to the
-- email path's RFC Message-ID bridge.
create table mailbox_messages (
  idempotency_key text        primary key,
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  task_id         text        references tasks (task_id),
  ref             text        not null default '',
  action          text        not null default '',
  status          text        not null default 'attempting'
                    check (status in ('attempting', 'sent', 'rejected')),
  error_code      text        not null default '',
  message_id      text        not null default '',
  thread_id       text        not null default '',
  recipients      text[]      not null default '{}',
  subject         text        not null default '',
  attempted_at    timestamptz not null default now(),
  updated_at      timestamptz not null default now()
);
create index mailbox_messages_task_idx on mailbox_messages (org_id, mode, task_id);
