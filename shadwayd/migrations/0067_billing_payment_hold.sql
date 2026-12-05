-- A dispute blocks new paid execution until an operator resolves the case.
-- It never deletes funding history or releases existing consumption exposure.
alter table billing_accounts add column payment_hold boolean not null default false;
create index billing_commands_reconciliation on billing_commands(available_at)
 where kind='provider_reconciliation' and state in ('pending','running');
