-- Answer links: how a person answers a question from an email or a text
-- without signing in.
--
-- A link is a token issued to one person for one decision on one channel. The
-- token is an HMAC the runtime can recompute (so a retried email carries the
-- same link), and only its SHA-256 is stored, so this table cannot be turned
-- back into working links. A link answers as its recipient: the decision's
-- route still decides whether that person may answer. It stops working when
-- the decision closes.
create table decision_links (
  token_hash      bytea       primary key check (length(token_hash) = 32),
  approval_id     text        not null references approvals (id) on delete cascade,
  org_id          text        not null references organizations (id),
  mode            text        not null check (mode in ('live', 'test')),
  -- The sign-in id and actor of the person the link was sent to.
  recipient_user  text        not null check (length(recipient_user) between 1 and 200),
  recipient_actor text        not null references actors (id),
  channel         text        not null check (channel in ('email', 'sms')),
  created_at      timestamptz not null default now(),
  -- First time the link opened its page, and when it answered. For audit;
  -- the decision's own status is what stops a second answer.
  opened_at       timestamptz,
  answered_at     timestamptz,
  unique (approval_id, recipient_user, channel)
);
