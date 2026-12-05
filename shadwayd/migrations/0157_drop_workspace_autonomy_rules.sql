-- A workspace's rules are workspace_rules, read live on every change. The
-- old default autonomy rules were copied into each mandate at Start; nothing
-- reads them now. Rules already signed into a mandate stay in its document.
drop table autonomy_rules;
alter table workspace_approval_settings drop column autonomy_customized;
