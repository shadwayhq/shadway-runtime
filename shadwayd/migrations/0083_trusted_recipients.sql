-- A destination proven by an identity provider (the admitting user's verified
-- primary email) is trusted without a challenge. The challenge columns stay
-- NOT NULL so binaries from before this migration can still scan every row
-- during a rolling deploy; a trusted row carries an already-expired sentinel
-- challenge instead. A trusted row records no delivery, so zero deliveries is
-- now valid and does not consume the daily verification budget.
alter table verified_recipients
 add column verification_source text not null default 'challenge'
  check (verification_source in ('challenge','identity_provider')),
 add column verified_by text,
 drop constraint verified_recipients_deliveries_check,
 add constraint verified_recipients_deliveries_check check (deliveries between 0 and 3);
