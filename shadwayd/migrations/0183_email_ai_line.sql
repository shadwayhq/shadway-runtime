-- Whether emails to people outside the workspace end with the line saying
-- Shadway, an AI assistant, wrote and sent them. On unless a workspace turns
-- it off.
alter table email_settings add column ai_line boolean not null default true;
