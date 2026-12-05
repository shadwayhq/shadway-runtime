-- name: LockRecipientOrganization :exec
select pg_advisory_xact_lock(hashtextextended('recipients:' || sqlc.arg(org_id)::text,0));

-- name: GetRecipientDestination :one
select * from verified_recipients where org_id=$1 and kind=$2 and destination=$3;

-- name: GetRecipientChallenge :one
select * from verified_recipients where org_id=$1 and challenge_id=$2 for update;

-- name: GetRecipientLimits :one
select count(*) filter (where kind=sqlc.arg(kind) and status<>'revoked')::bigint as active,
 coalesce(sum(deliveries) filter (where delivery_day=sqlc.arg(delivery_day)),0)::bigint as deliveries
from verified_recipients where org_id=sqlc.arg(org_id);

-- name: CreateRecipientChallenge :exec
insert into verified_recipients (id,org_id,kind,destination,status,challenge_id,proof_hash,challenge_expires_at,delivery_day,deliveries)
values ($1,$2,$3,$4,'pending',$5,$6,$7,$8,1)
on conflict (org_id,kind,destination) do update
set status='pending',challenge_id=excluded.challenge_id,proof_hash=excluded.proof_hash,
 challenge_expires_at=excluded.challenge_expires_at,attempts=0,
 deliveries=case when verified_recipients.delivery_day=excluded.delivery_day then verified_recipients.deliveries+1 else 1 end,
 delivery_day=excluded.delivery_day,verified_at=null,revoked_at=null,
 verification_source='challenge',verified_by=null;

-- TrustRecipient records a destination an identity provider already proved.
-- Its sentinel challenge is expired at insert and its proof hash is random, so
-- it can never be redeemed through VerifyRecipient. An already-verified row is
-- left untouched, which keeps the first verification's provenance.
-- name: TrustRecipient :execrows
insert into verified_recipients (id,org_id,kind,destination,status,challenge_id,proof_hash,challenge_expires_at,
 delivery_day,deliveries,verified_at,verification_source,verified_by)
values ($1,$2,$3,$4,'verified',$5,$6,now(),$7,0,now(),sqlc.arg(verification_source),sqlc.arg(verified_by))
on conflict (org_id,kind,destination) do update
set status='verified',verified_at=now(),revoked_at=null,
 verification_source=excluded.verification_source,verified_by=excluded.verified_by
where verified_recipients.status<>'verified';

-- name: IncrementRecipientAttempt :exec
update verified_recipients set attempts=attempts+1 where org_id=$1 and challenge_id=$2 and attempts<5;

-- name: VerifyRecipientChallenge :exec
update verified_recipients set status='verified',verified_at=now() where org_id=$1 and challenge_id=$2;

-- name: RevokeRecipient :execrows
update verified_recipients set status='revoked',revoked_at=coalesce(revoked_at,now()) where org_id=$1 and id=$2;

-- name: ListVerifiedRecipients :many
select id,kind,destination,status,challenge_id,verified_at,challenge_expires_at,attempts,created_at from verified_recipients
where org_id=$1 and status<>'revoked' order by created_at,id;

-- name: RecipientPermitted :one
select exists(select 1 from verified_recipients where org_id=$1 and kind=$2 and destination=$3 and status='verified');

-- name: CompleteRecipientCommand :exec
update billing_commands set state='succeeded',result=$2,completed_at=now()
where id=$1 and state='pending' and kind in ('recipient_verify','recipient_revoke');
