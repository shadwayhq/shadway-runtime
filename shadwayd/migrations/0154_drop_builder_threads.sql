-- Shadway writes and changes actions itself, and a person changes one by
-- asking on the action's page; nobody builds an action in a chat. Builder
-- threads and their messages go, with the columns that told them apart from
-- job threads. The transcript's append-only trigger is bypassed for this one
-- deletion and re-enabled immediately after.
alter table thread_messages disable trigger thread_messages_append_only;
delete from thread_messages where thread_id in (select id from threads where kind = 'builder');
alter table thread_messages enable trigger thread_messages_append_only;
delete from threads where kind = 'builder';

alter table threads drop constraint threads_state_check;
alter table threads drop constraint threads_builder_kind;
alter table threads drop column builder;
alter table threads drop column kind;
alter table threads
  add constraint threads_state_check check (state in ('drafting', 'ready', 'launching', 'live'));
