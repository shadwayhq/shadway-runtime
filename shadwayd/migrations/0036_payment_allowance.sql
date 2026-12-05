-- P11: the payment sink and the spending cap a standing consent may carry.
--
-- A payment disclosure is bound to one purchase by an Agentic Commerce Protocol
-- Allowance (reason, max_amount, currency, checkout_session_id, merchant_id,
-- expires_at). The allowance itself needs no column: it travels inside the
-- authorization's intent jsonb, which is already the immutable record of exactly
-- what was allowed.
--
-- What does need columns is the standing half. A consent rule for a payment is
-- not "you may pay this merchant", it is "you may pay this merchant up to this
-- much, in this currency". Without the cap, remembering a $5 approval would
-- silently authorize a $5,000 one at the same destination. The three columns
-- below are that cap, and the check constraint makes them inseparable from the
-- payment sink in both directions: a payment rule must carry a cap, and no other
-- rule may.

alter table protected.consent_rules
  drop constraint consent_rules_sink_check;

alter table protected.consent_rules
  add constraint consent_rules_sink_check check (sink in (
    'browser_field', 'phone_counterparty', 'api_field', 'upload', 'payment'));

alter table protected.consent_rules
  add column allowance_max_amount  bigint,
  add column allowance_currency    text,
  add column allowance_merchant_id text;

alter table protected.consent_rules
  add constraint consent_rules_payment_cap_check check (
    case when sink = 'payment' then
      allowance_max_amount is not null and allowance_max_amount > 0
      and allowance_currency ~ '^[a-z]{3}$'
      and allowance_merchant_id is not null
      and length(allowance_merchant_id) between 1 and 256
    else
      allowance_max_amount is null
      and allowance_currency is null
      and allowance_merchant_id is null
    end);
