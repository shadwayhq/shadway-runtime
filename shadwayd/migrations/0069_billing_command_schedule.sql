-- Bound periodic funding scans by organization and command kind.
create index billing_commands_org_kind_created on billing_commands(org_id,kind,created_at desc);
