-- A wake can compile its prompt more than once: each evidence inspection
-- round recompiles and records its own row under a distinct id. The one row
-- per (task, wake) rule made the second round fail the job's step. The id
-- alone keeps a replayed recording idempotent; this index serves the reads.
alter table compiled_contexts drop constraint compiled_contexts_task_id_wake_key;
create index compiled_contexts_task_wake_idx on compiled_contexts (task_id, wake, at);
