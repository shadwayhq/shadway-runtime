-- browser_visit_steps and browser_frames: what a person watching a website
-- visit sees, as steps in plain words and the frames Shadway keeps itself.

-- LastBrowserVisitStep locks a run's newest step so appending an act either
-- extends it or starts the next one, never both.
-- name: LastBrowserVisitStep :one
select * from browser_visit_steps
where run_id = $1
order by seq desc
limit 1
for update;

-- name: InsertBrowserVisitStep :one
insert into browser_visit_steps (id, run_id, org_id, mode, seq, text, url, state, acts)
values ($1, $2, $3, $4, $5, $6, $7, 'working', 1)
returning *;

-- ExtendBrowserVisitStep counts one more act on the step being worked on.
-- name: ExtendBrowserVisitStep :exec
update browser_visit_steps set
  acts = acts + 1,
  url = case when sqlc.arg(url)::text = '' then url else sqlc.arg(url)::text end
where id = $1;

-- EndBrowserVisitStep closes a step with how it ended.
-- name: EndBrowserVisitStep :exec
update browser_visit_steps set state = $2, ended_at = coalesce(ended_at, now())
where id = $1;

-- EndOpenBrowserVisitSteps closes whatever step a run left open when it
-- settles or pauses.
-- name: EndOpenBrowserVisitSteps :exec
update browser_visit_steps set state = $2, ended_at = coalesce(ended_at, now())
where run_id = $1 and state = 'working';

-- ReopenBrowserVisitStep marks a step that paused for a person as worked on
-- again once the run picks it back up.
-- name: ReopenBrowserVisitStep :exec
update browser_visit_steps set state = 'working', ended_at = null
where run_id = $1 and state = 'waiting';

-- name: ListBrowserVisitSteps :many
select * from browser_visit_steps
where run_id = $1
order by seq
limit 500;

-- name: InsertBrowserFrame :one
insert into browser_frames (id, run_id, org_id, mode, seq, step_seq, url, title, object_key, width, height, bytes, retain_until)
values ($1, $2, $3, $4,
  coalesce((select max(f.seq) from browser_frames f where f.run_id = $2), 0) + 1,
  $5, $6, $7, $8, $9, $10, $11, $12)
returning *;

-- name: CountBrowserFrames :one
select count(*)::int from browser_frames where run_id = $1;

-- ListExpiredBrowserFrames finds frames past their retention, oldest first.
-- name: ListExpiredBrowserFrames :many
select * from browser_frames
where retain_until <= sqlc.arg(now)
order by retain_until
limit sqlc.arg(batch);

-- name: DeleteBrowserFrame :exec
delete from browser_frames where id = $1;

-- name: ListBrowserFrames :many
select * from browser_frames
where run_id = $1
order by seq
limit 2000;

-- name: LatestBrowserFrame :one
select * from browser_frames
where run_id = $1
order by seq desc
limit 1;

-- BrowserRunVersion is the cheap change marker a run's stream compares before
-- reading the whole visit.
-- name: BrowserRunVersion :one
select
  r.updated_at,
  (select count(*) from browser_visit_steps s where s.run_id = r.id)::bigint as steps,
  coalesce((select max(s.acts) from browser_visit_steps s where s.run_id = r.id and s.state = 'working'), 0)::int as working_acts,
  (select count(*) from browser_visit_steps s where s.run_id = r.id and s.ended_at is not null)::bigint as ended,
  coalesce((select max(f.seq) from browser_frames f where f.run_id = r.id), 0)::int as frames,
  (select count(*) from browser_run_notes n where n.run_id = r.id)::bigint as notes,
  (select count(*) from browser_run_notes n where n.run_id = r.id and n.delivered_at is not null)::bigint as notes_read
from browser_runs r
where r.id = $1;

-- name: InsertBrowserRunNote :one
insert into browser_run_notes (id, run_id, org_id, mode, author_actor_id, body)
values ($1, $2, $3, $4, $5, $6)
returning *;

-- name: ListBrowserRunNotes :many
select * from browser_run_notes where run_id = $1 order by created_at, id;

-- MarkBrowserRunNotesDelivered stamps the notes a step carried to the model.
-- name: MarkBrowserRunNotesDelivered :exec
update browser_run_notes set delivered_at = now()
where run_id = $1 and id = any(sqlc.arg(ids)::text[]) and delivered_at is null;
