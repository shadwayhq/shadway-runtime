-- ── entitlements: add the research add-on ────────────────────────────────────
-- "research" is the Exa-backed public-web search and retrieval family. Like
-- browser it is runtime-ephemeral: a grant enables execution but provisions no
-- managed resource. The addon catalog and the beta-standard plan already carry
-- it; widen the check constraint so the grant can actually be written.
alter table entitlements drop constraint entitlements_addon_check;
alter table entitlements add constraint entitlements_addon_check
  check (addon in ('email', 'mailbox', 'phone', 'sms', 'browser', 'research'));
