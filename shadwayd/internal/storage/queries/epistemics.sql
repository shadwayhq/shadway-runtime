-- The epistemic read model: issues, information needs, and the epistemic view
-- of assertions. Writes are idempotent upserts keyed by the row's derived id,
-- so a retried resolver step neither duplicates a row nor loses a state change.
-- epistemic_status is written by the runtime after it computes the status from
-- the assertion's evidence; the model never supplies it.

-- ── issues ───────────────────────────────────────────────────────────────────

-- UpsertIssue writes an issue and, on a repeat, advances its mutable fields.
-- created_at is set once on insert; a conflict keeps it and moves only the
-- state and the asked/answered links.
-- name: UpsertIssue :exec
insert into issues (
  id, org_id, mode, mandate_id, task_id, question, class, state,
  asked_of, asked_evidence_id, answered_evidence_id, created_at, updated_at
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)
on conflict (id) do update set
  question             = excluded.question,
  class                = excluded.class,
  state                = excluded.state,
  asked_of             = excluded.asked_of,
  asked_evidence_id    = excluded.asked_evidence_id,
  answered_evidence_id = excluded.answered_evidence_id,
  updated_at           = excluded.updated_at;

-- name: GetIssue :one
select * from issues where id = $1 and org_id = $2 and mode = $3;

-- ListTaskIssues returns a task's issues oldest first — the deterministic order
-- the reader loads the working set in.
-- name: ListTaskIssues :many
select * from issues
where task_id = $1 and org_id = $2 and mode = $3
order by created_at, id
limit $4;

-- ListMandateIssues returns one mandate's page newest first for the public API.
-- The cursor is the (created_at, id) of the previous page's last row.
-- name: ListMandateIssues :many
select * from issues
where org_id = $1 and mode = $2 and mandate_id = $3
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $4;

-- ── information_needs ─────────────────────────────────────────────────────────

-- name: UpsertInformationNeed :exec
insert into information_needs (
  id, org_id, mode, mandate_id, task_id, issue_id, question,
  required_classes, domains, disconfirming, status, rounds, created_at, updated_at
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13)
on conflict (id) do update set
  issue_id      = excluded.issue_id,
  question      = excluded.question,
  required_classes = excluded.required_classes,
  domains       = excluded.domains,
  disconfirming = excluded.disconfirming,
  status        = excluded.status,
  rounds        = excluded.rounds,
  updated_at    = excluded.updated_at;

-- name: GetInformationNeed :one
select * from information_needs where id = $1 and org_id = $2 and mode = $3;

-- ListTaskInformationNeeds returns a task's needs oldest first.
-- name: ListTaskInformationNeeds :many
select * from information_needs
where task_id = $1 and org_id = $2 and mode = $3
order by created_at, id
limit $4;

-- ListMandateInformationNeeds returns a page of one mandate's needs newest first,
-- for the public read API. An optional issue id narrows it to the needs that
-- advance a single question. The cursor is the previous page's last (created_at, id).
-- name: ListMandateInformationNeeds :many
select * from information_needs
where org_id = $1 and mode = $2 and mandate_id = $3
  and (sqlc.narg('issue_id')::text is null or issue_id = sqlc.narg('issue_id')::text)
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $4;

-- ── assertions (epistemic view) ──────────────────────────────────────────────

-- UpsertAssertion writes an assertion with its epistemic columns. status is the
-- legacy open/verified/refuted flag kept for older readers; epistemic_status is
-- the richer runtime verdict. A repeat advances the status, the evidence links,
-- and the inherited security label — the fields a re-run of the resolver moves.
-- name: UpsertAssertion :exec
insert into assertions (
  id, org_id, mode, mandate_id, statement, asserted_by_kind, asserted_by_ref,
  status, evidence_ids, class, epistemic_status, contradicts_evidence_ids,
  issue_id, task_id, confidentiality, readers, created_at
) values ($1, $2, $3, $4, $5, $6, $7, 'open', $8, $9, $10, $11, $12, $13, $14, $15, $16)
on conflict (id) do update set
  statement                = excluded.statement,
  asserted_by_kind         = excluded.asserted_by_kind,
  asserted_by_ref          = excluded.asserted_by_ref,
  evidence_ids             = excluded.evidence_ids,
  class                    = excluded.class,
  epistemic_status         = excluded.epistemic_status,
  contradicts_evidence_ids = excluded.contradicts_evidence_ids,
  issue_id                 = excluded.issue_id,
  confidentiality          = excluded.confidentiality,
  readers                  = excluded.readers;

-- name: GetAssertion :one
select * from assertions where id = $1 and org_id = $2 and mode = $3;

-- ListTaskAssertions returns a task's assertions oldest first.
-- name: ListTaskAssertions :many
select * from assertions
where task_id = $1 and org_id = $2 and mode = $3
order by created_at, id
limit $4;

-- ListMandateAssertions returns one mandate's page newest first for the public
-- API. The cursor is the (created_at, id) of the previous page's last row.
-- name: ListMandateAssertions :many
select * from assertions
where org_id = $1 and mode = $2 and mandate_id = $3
  and (
    sqlc.narg('after_created')::timestamptz is null
    or (created_at, id) < (sqlc.narg('after_created')::timestamptz, sqlc.narg('after_id')::text)
  )
order by created_at desc, id desc
limit $4;
