-- Replies and outside people for decisions.
--
-- A link can now be for someone outside the workspace (a vendor), who has no
-- sign-in id or actor, only an email address. Every link also gets a reply
-- key: the question email's Reply-To is q-<key>@<reply domain>, so a reply
-- lands on its link. Like the token, the key is a MAC the runtime recomputes,
-- and only its SHA-256 is stored.
alter table decision_links alter column recipient_user drop not null;
alter table decision_links alter column recipient_actor drop not null;
alter table decision_links add column recipient_email text
  check (recipient_email is null or length(recipient_email) between 3 and 320);
alter table decision_links add column reply_hash bytea unique
  check (reply_hash is null or length(reply_hash) = 32);
-- A member's link answers as them; an outside link answers as its address.
alter table decision_links add constraint decision_links_recipient
  check ((recipient_user is not null and recipient_actor is not null) or recipient_email is not null);
alter table decision_links drop constraint decision_links_approval_id_recipient_user_channel_key;
create unique index decision_links_recipient_idx
  on decision_links (approval_id, coalesce(recipient_user, ''), coalesce(recipient_email, ''), channel);

-- An outside question is mailed to an address, not a workspace member, so
-- its delivery names the address in user_id ("email:<address>") and has its
-- own kind: no membership check, no notification preferences.
alter table notification_deliveries drop constraint notification_deliveries_kind_check;
alter table notification_deliveries add constraint notification_deliveries_kind_check
  check (kind in ('approval', 'task_finished', 'task_failed', 'inbound_message', 'decision_outside'));
