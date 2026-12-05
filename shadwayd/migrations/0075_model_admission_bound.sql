-- Preserve verified operational input bounds without rewriting older snapshots.
-- Zero identifies legacy model snapshots that cannot authorize managed inference.
alter table billing_rate_snapshots add column max_input_tokens bigint not null default 0
 check(max_input_tokens>=0);
