-- EnsureDecisionLink records a link once. The token is deterministic, so a
-- retried email issues the same row.
-- A link issued before replies existed gains its reply key and address.
-- name: EnsureDecisionLink :exec
insert into decision_links (token_hash, approval_id, org_id, mode, recipient_user, recipient_actor, channel, recipient_email, reply_hash)
values ($1, $2, $3, $4, sqlc.narg('recipient_user'), sqlc.narg('recipient_actor'), $5, sqlc.narg('recipient_email'), sqlc.narg('reply_hash'))
on conflict (token_hash) do update set
  reply_hash = coalesce(decision_links.reply_hash, excluded.reply_hash),
  recipient_email = coalesce(decision_links.recipient_email, excluded.recipient_email);

-- GetDecisionLink resolves a token to its link and the decision it answers.
-- name: GetDecisionLink :one
select l.token_hash, l.approval_id, l.org_id, l.mode, l.recipient_user, l.recipient_actor, l.channel,
       l.opened_at, l.answered_at, l.recipient_email, o.name as org_name
from decision_links l
  join organizations o on o.id = l.org_id
where l.token_hash = $1;

-- GetDecisionLinkByReply resolves a reply address's key to its link.
-- name: GetDecisionLinkByReply :one
select l.token_hash, l.approval_id, l.org_id, l.mode, l.recipient_user, l.recipient_actor, l.channel,
       l.opened_at, l.answered_at, l.recipient_email, o.name as org_name
from decision_links l
  join organizations o on o.id = l.org_id
where l.reply_hash = $1;

-- MarkDecisionLinkOpened stamps the first time a link's page was opened.
-- name: MarkDecisionLinkOpened :exec
update decision_links set opened_at = $2 where token_hash = $1 and opened_at is null;

-- MarkDecisionLinkAnswered stamps the link that answered its decision.
-- name: MarkDecisionLinkAnswered :exec
update decision_links set answered_at = $2 where token_hash = $1 and answered_at is null;

-- ActorForUser maps a person's sign-in id to their actor in a workspace.
-- name: ActorForUser :one
select actor_id from federated_users
where provider = 'clerk' and external_user_id = $1 and organization_id = $2;

-- MandateStarterUser is the sign-in id of the person who started a job.
-- name: MandateStarterUser :one
select fu.external_user_id from mandates m
join federated_users fu on fu.actor_id = m.created_by and fu.organization_id = m.org_id and fu.provider = 'clerk'
where m.id = $1;
