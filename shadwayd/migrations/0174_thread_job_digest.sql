-- The job summary a thread last showed. Progress lives in job_progress and the
-- mandate, outside the thread row; when the narrator sees it change, it bumps
-- the thread's version so every open stream, on any instance, re-reads the
-- thread and shows the new header.
alter table threads add column job_digest text;
