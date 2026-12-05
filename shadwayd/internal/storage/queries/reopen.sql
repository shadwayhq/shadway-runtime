-- Reopening a finished job because the contact it worked with wrote back.

-- ReopenTerminalMandate moves a completed, failed, or expired mandate back to
-- created under a new authority version with a fresh expiry. A canceled
-- mandate never reopens: a person ended it on purpose. The expected status and
-- version fence a concurrent reopen or amendment.
-- name: ReopenTerminalMandate :one
update mandates
set status = 'created', expires_at = sqlc.narg('expires_at')::timestamptz,
    authority_version = sqlc.arg('next_version')::integer,
    capability_revision_ids = sqlc.arg('capability_revision_ids')::text[],
    pause_requested = false, pause_kind = null, current_summary = sqlc.arg('summary')::text,
    waiting_on = null, current_approval_id = null,
    status_seq = status_seq + 1, updated_at = sqlc.arg('at')::timestamptz
where id = sqlc.arg('id')::text and org_id = sqlc.arg('org_id')::text and mode = sqlc.arg('mode')::text
  and status = sqlc.arg('expected_status')::text and status in ('completed', 'failed', 'expired')
  and authority_version = sqlc.arg('expected_version')::integer
returning status_seq;

-- EnsureOrganizationActor mints the one organization actor for a tenant
-- scope, the author of work the runtime starts on the org's behalf (a reopen
-- or intake job triggered by an inbound message). A race inserts nothing.
-- name: EnsureOrganizationActor :exec
insert into actors (id, org_id, mode, type, display_name)
values ($1, $2, $3, 'organization', $4)
on conflict (org_id, mode) where type = 'organization' do nothing;

-- name: GetOrganizationActor :one
select * from actors where org_id = $1 and mode = $2 and type = 'organization';
