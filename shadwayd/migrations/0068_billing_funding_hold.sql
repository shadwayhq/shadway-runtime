-- Definitively conflicting funding evidence stops new exposure. A provider
-- outage alone never sets this hold; existing confirmed envelopes remain usable.
alter table billing_accounts add column funding_hold boolean not null default false;
