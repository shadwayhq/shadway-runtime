-- A message now starts its job in the same reply, and a change to a running
-- job applies at once, so threads no longer wait in `ready` for a Start press
-- or hold a proposed command for a confirm. A thread left `ready` becomes a
-- plain conversation: the person asks again and the job starts. The draft and
-- summary columns stay; a start reserves its job's configuration in them.
update threads set state = 'drafting', draft = null, summary = null, launch = null
where state = 'ready';

alter table threads drop constraint threads_state_check;
alter table threads add constraint threads_state_check check (state in ('drafting', 'launching', 'live'));

alter table threads drop column pending_command;
