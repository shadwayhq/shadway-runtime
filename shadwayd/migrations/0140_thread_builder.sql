-- Builder threads: a chat that builds a custom action or automation as a
-- recipe graph instead of drafting a job. The thread row keeps the working
-- graph and everything the builder is waiting on (questions, policies,
-- connections, a proposed change), so a reply updates it in the same locked
-- write as the transcript and a resent message can never apply an edit twice.

-- kind separates a job thread (drafts, starts, then follows a job) from a
-- builder thread. Every existing thread is a job thread.
alter table threads
  add column kind text not null default 'job' check (kind in ('job', 'builder'));

-- builder is the builder's working state, owned by the threads package. It is
-- null on job threads and never null on builder threads.
alter table threads add column builder jsonb;
alter table threads
  add constraint threads_builder_kind check ((kind = 'builder') = (builder is not null));

-- A builder thread moves building → ready (checks passed) → published, and
-- to live once an automation is turned on. A job thread keeps its states.
alter table threads drop constraint threads_state_check;
alter table threads
  add constraint threads_state_check check (
    (kind = 'job' and state in ('drafting', 'ready', 'launching', 'live'))
    or (kind = 'builder' and state in ('building', 'ready', 'published', 'live'))
  );
