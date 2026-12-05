-- Email inside the job (docs/EMAIL.md).
--
-- job_emails is the record people read: every email a job sends or receives,
-- whichever provider carried it. The providers' own send stores
-- (email_messages, mailbox_messages) stay what they are, the idempotency
-- ledger; this table is what the job page, the batch view and the settings
-- page count from.
--
-- An outbound email is written when the job asks to send it, as 'scheduled'
-- with the time it leaves (send_at). Until then a person can edit or stop it.
-- The body is sealed: the app opens it for people who can see the job.
create table job_emails (
  id                  text        primary key,
  org_id              text        not null references organizations (id),
  mode                text        not null check (mode in ('live', 'test')),
  mandate_id          text        not null,
  task_id             text        references tasks (task_id),
  -- The email.send operation an outbound email waits and sends in.
  operation_id        text        not null default '',
  -- Emails a job sends to many people with one subject in a short time share
  -- a batch, so the job shows them as one send and can stop the rest.
  batch_id            text        not null default '',
  direction           text        not null check (direction in ('out', 'in')),
  action              text        not null default '',
  idempotency_key     text        not null default '',
  sender_kind         text        not null default 'mailbox' check (sender_kind in ('mailbox', 'shadway')),
  from_address        text        not null default '',
  from_name           text        not null default '',
  recipients          text[]      not null default '{}',
  cc                  text[]      not null default '{}',
  subject             text        not null default '' check (length(subject) <= 998),
  body_ciphertext     bytea,
  body_html           boolean     not null default false,
  -- [{name, media_type, size_bytes}] — names only; the files live with the job.
  attachments         jsonb       not null default '[]',
  thread_id           text        not null default '',
  message_id          text        not null default '',
  provider_message_id text        not null default '',
  rfc_message_id      text        not null default '',
  -- The outbound email an inbound one answers, or a bounce reports.
  reply_to_email_id   text        references job_emails (id),
  status              text        not null check (status in (
                        'scheduled', 'sending', 'sent', 'delivered', 'replied',
                        'bounced', 'complained', 'failed', 'stopped', 'received')),
  error               text        not null default '' check (length(error) <= 1000),
  send_at             timestamptz,
  sent_at             timestamptz,
  delivered_at        timestamptz,
  edited_by           text        references actors (id),
  edited_at           timestamptz,
  stopped_by          text        references actors (id),
  created_at          timestamptz not null default now(),
  updated_at          timestamptz not null default now()
);
create index job_emails_mandate_idx on job_emails (org_id, mode, mandate_id, created_at);
create unique index job_emails_key_idx on job_emails (idempotency_key) where idempotency_key <> '';
create index job_emails_provider_idx on job_emails (provider_message_id) where provider_message_id <> '';
create index job_emails_thread_idx on job_emails (org_id, mode, thread_id) where thread_id <> '';
create index job_emails_batch_idx on job_emails (batch_id) where batch_id <> '';
-- Pacing and the daily limit read the latest and today's sends per address.
create index job_emails_sender_idx on job_emails (org_id, mode, lower(from_address), send_at)
  where direction = 'out';

-- How every email in a workspace works. One row per workspace, created on
-- first change; a missing row reads as the defaults below. Hours are minutes
-- from midnight in the recipient's time zone when it can be told, else the
-- job owner's; weekdays is a bitmask with bit 0 = Sunday (62 = Monday to
-- Friday).
create table email_settings (
  org_id        text        not null references organizations (id),
  mode          text        not null check (mode in ('live', 'test')),
  hold_seconds  smallint    not null default 30 check (hold_seconds between 0 and 600),
  hours_start   smallint    not null default 480 check (hours_start between 0 and 1439),
  hours_end     smallint    not null default 1080 check (hours_end between 1 and 1440),
  weekdays      smallint    not null default 62 check (weekdays between 1 and 127),
  -- Per sending address per day. Google allows 2,000 for Workspace; the
  -- default leaves room for the person's own mail.
  daily_limit   integer     not null default 1500 check (daily_limit between 1 and 10000),
  -- 'anyone': rules decide. 'known': people at the workspace and people it
  -- has emailed before; anyone new asks the job owner first.
  audience      text        not null default 'anyone' check (audience in ('anyone', 'known')),
  updated_at    timestamptz not null default now(),
  updated_by    text        references actors (id),
  primary key (org_id, mode),
  check (hours_end > hours_start)
);

-- The do-not-email list: no job emails these addresses. A person who asks
-- Shadway to stop is added automatically; a person can take them off.
create table email_suppressions (
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  address         text        not null check (address = lower(address) and length(address) between 3 and 320),
  reason          text        not null check (reason in ('asked', 'bounced', 'added')),
  added_by        text        references actors (id),
  source_email_id text        references job_emails (id),
  created_at      timestamptz not null default now(),
  primary key (org_id, mode, address)
);

-- The lines under a person's name in every email a job sends for them.
create table person_signatures (
  actor_id   text        primary key references actors (id) on delete cascade,
  org_id     text        not null references organizations (id),
  title      text        not null default '' check (length(title) <= 120),
  phone      text        not null default '' check (length(phone) <= 40),
  updated_at timestamptz not null default now()
);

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
  'action.made', 'action.used', 'email.updated'));
