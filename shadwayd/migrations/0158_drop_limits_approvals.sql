-- What asks a person first is the workspace's rules (workspace_rules), such
-- as a money band that asks Finance. The limits keep only hard caps.
alter table workspace_limits drop column approval_above, drop column require_approval_for;
