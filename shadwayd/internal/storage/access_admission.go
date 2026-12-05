package storage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

var ErrInvitationInvalid = errors.New("invitation unavailable")
var ErrRateLimited = errors.New("too many requests")

type AccessRequest struct {
	ID        string     `json:"id"`
	Email     string     `json:"email"`
	Reason    string     `json:"reason"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	InvitedAt *time.Time `json:"invited_at"`
}
type Invitation struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s *Store) RequestAccess(ctx context.Context, email, reason, bucket string) error {
	// Commit rate accounting even when a request is denied.
	_, err := s.pool.Exec(ctx, `delete from admission_rate_limits where expires_at < now()`)
	if err != nil {
		return err
	}
	var hits int
	err = s.pool.QueryRow(ctx, `insert into admission_rate_limits(bucket,hits,expires_at) values($1,1,now()+interval '1 hour')
 on conflict(bucket) do update set hits=admission_rate_limits.hits+1 returning hits`, bucket).Scan(&hits)
	if err != nil {
		return err
	}
	if hits > 5 {
		return ErrRateLimited
	}
	// Duplicate requests cannot overwrite a reviewed application or reset approval.
	_, err = s.pool.Exec(ctx, `insert into access_requests(id,email,reason) values($1,$2,$3) on conflict(email) do nothing`, ids.New("ar"), email, reason)
	return err
}
func (s *Store) ListAccessRequests(ctx context.Context, before time.Time) ([]AccessRequest, error) {
	rows, err := s.pool.Query(ctx, `select id,email,reason,status,created_at,invited_at from access_requests where created_at < $1 order by created_at desc,id limit 100`, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccessRequest{}
	for rows.Next() {
		var r AccessRequest
		if err := rows.Scan(&r.ID, &r.Email, &r.Reason, &r.Status, &r.CreatedAt, &r.InvitedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) IgnoreAccessRequest(ctx context.Context, id string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var email string
	err = tx.QueryRow(ctx, `update access_requests set status='ignored' where id=$1 and status <> 'joined' returning email`, id).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvitationInvalid
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update invitations set revoked_at=now() where email=$1 and accepted_at is null and revoked_at is null`, email)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Store) CreateInvitation(ctx context.Context, requestID string, hash []byte) (Invitation, error) {
	var inv Invitation
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return inv, err
	}
	defer tx.Rollback(ctx)
	// Serialize approvals for this application. Sending is outside the transaction.
	err = tx.QueryRow(ctx, `select email from access_requests where id=$1 and status <> 'joined' for update`, requestID).Scan(&inv.Email)
	if errors.Is(err, pgx.ErrNoRows) {
		return inv, ErrInvitationInvalid
	}
	if err != nil {
		return inv, err
	}
	if _, err = tx.Exec(ctx, `update access_requests set status='pending' where id=$1 and status='ignored'`, requestID); err != nil {
		return inv, err
	}
	inv.ID = ids.New("inv")
	err = tx.QueryRow(ctx, `insert into invitations(id,email,token_hash,expires_at) values($1,$2,$3,now()+interval '7 days') returning expires_at`, inv.ID, inv.Email, hash).Scan(&inv.ExpiresAt)
	if err != nil {
		return inv, err
	}
	return inv, tx.Commit(ctx)
}
func (s *Store) InvitationSent(ctx context.Context, id string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var email string
	err = tx.QueryRow(ctx, `update invitations set sent_at=now() where id=$1 and revoked_at is null returning email`, id).Scan(&email)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update access_requests set status='invited',invited_at=now() where email=$1 and status in ('pending','invited')`, email)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Store) RevokeInvitation(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `update invitations set revoked_at=now() where id=$1 and accepted_at is null`, id)
	return err
}
func (s *Store) LookupInvitation(ctx context.Context, hash []byte) (Invitation, error) {
	var inv Invitation
	err := s.pool.QueryRow(ctx, `select id,email,expires_at from invitations where token_hash=$1 and expires_at>now() and accepted_at is null and revoked_at is null`, hash).Scan(&inv.ID, &inv.Email, &inv.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return inv, ErrInvitationInvalid
	}
	return inv, err
}

// AdmissionGrants is what a newly admitted workspace starts with. Existing
// members resolved by Admit receive none of it again.
type AdmissionGrants struct {
	// RecipientEmail is the admitting user's canonical, identity-provider
	// verified primary email. It becomes a verified recipient so a Sandbox
	// workspace can email its owner without a challenge. Empty skips it.
	RecipientEmail string
	// Plan is the operational plan to activate. Sandbox binds the admitting
	// user as the verified owner. Empty leaves the workspace without a plan.
	Plan billingplan.Name
	// Addons are granted to the workspace if it has never held them, such as
	// mailbox so onboarding can connect Gmail or Outlook. Granting only
	// enables an add-on; anything it needs (a connection, a number) is a
	// separate step. The names are entitlements.Addons keys; storage cannot
	// import that package without a cycle.
	Addons []string
}

// admissionEntitlementPlan labels add-ons granted by admission rather than by
// an operator or a purchase.
const admissionEntitlementPlan = "admission"

// Admit binds a verified Clerk identity to a workspace. For a Clerk org that is
// already an admitted workspace, any member joins it (or resolves to their
// existing membership). Otherwise Admit creates the workspace: that requires
// an org admin with no prior admission, an open registration mode or a
// matching invitation, which it consumes atomically along with grants.
//
// name is the person's name from Clerk. Empty falls back to their email, then
// their user id, so a person is never shown nameless; a non-empty name also
// replaces whatever an earlier admission stored.
func (s *Store) Admit(ctx context.Context, identity sessionauth.Identity, name, email string, hash []byte, registrationMode, apiVersion string, grants AdmissionGrants) (FederatedPrincipal, error) {
	var out FederatedPrincipal
	displayName := cmp.Or(name, email, identity.UserID)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	// A user can have only one first admission even across concurrent Clerk orgs.
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,1))`, identity.UserID); err != nil {
		return out, err
	}
	if identity.OrganizationID == "" {
		return out, ErrAccessRequired
	}
	q := s.q.WithTx(tx)
	provider := "clerk"
	// Taken before the membership and occupancy reads so a concurrent first
	// admission of the same Clerk org cannot interleave with a join.
	if err = q.LockFederatedOrganization(ctx, sqlcgen.LockFederatedOrganizationParams{Column1: &provider, Column2: &identity.OrganizationID}); err != nil {
		return out, err
	}
	var workspaceID string
	err = tx.QueryRow(ctx, `select organization_id from federated_organizations where provider='clerk' and external_organization_id=$1`, identity.OrganizationID).Scan(&workspaceID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if workspaceID != "" {
		// The Clerk org is already an admitted workspace. Its own admins control
		// Clerk membership, so any verified member joins (or resolves to) it
		// without an invitation or registration-mode check. Joining adds a human
		// actor; the workspace's plan was settled at admission.
		out, err = provisionFederated(ctx, q, "clerk", identity.OrganizationID, identity.UserID, identity.OrganizationName, displayName, "live", apiVersion)
		if err != nil {
			return out, err
		}
		if name != "" {
			if err = q.RenameFederatedActor(ctx, sqlcgen.RenameFederatedActorParams{ID: out.ActorID, DisplayName: name}); err != nil {
				return out, fmt.Errorf("rename member: %w", err)
			}
		}
		// A workspace admitted before an add-on was granted at admission gets
		// it the next time anyone passes through here. One that has ever had
		// it (an admin may have turned it off) is left as it is.
		if _, err = grantMissingAddons(ctx, q, out.OrgID, grants.Addons); err != nil {
			return out, err
		}
		return out, tx.Commit(ctx)
	}
	// Creating a workspace is a user's one first admission: someone already
	// admitted elsewhere cannot create another.
	var admitted bool
	err = tx.QueryRow(ctx, `select exists(select 1 from federated_users where provider='clerk' and external_user_id=$1)`, identity.UserID).Scan(&admitted)
	if err != nil {
		return out, err
	}
	if admitted || identity.OrganizationRole != "org:admin" {
		return out, ErrAccessRequired
	}
	if registrationMode == "disabled" {
		return out, ErrAccessRequired
	}
	var invID string
	if len(hash) > 0 {
		err = tx.QueryRow(ctx, `select id from invitations where token_hash=$1 and email=$2 and expires_at>now() and accepted_at is null and revoked_at is null for update`, hash, email).Scan(&invID)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, ErrInvitationInvalid
		}
		if err != nil {
			return out, err
		}
	} else if registrationMode != "open" {
		return out, ErrAccessRequired
	}
	out, err = provisionFederated(ctx, q, "clerk", identity.OrganizationID, identity.UserID, identity.OrganizationName, displayName, "live", apiVersion)
	if err != nil {
		return out, err
	}
	// Grants commit with the workspace: a workspace that exists without its
	// plan would fail closed at dispatch with no way for the user to recover.
	if err = applyAdmissionGrants(ctx, q, out, identity.UserID, grants); err != nil {
		return out, err
	}
	if invID != "" {
		_, err = tx.Exec(ctx, `update invitations set accepted_at=now(),accepted_by=$2 where id=$1`, invID, identity.UserID)
		if err != nil {
			return out, err
		}
		_, err = tx.Exec(ctx, `update invitations set revoked_at=now() where email=$1 and id<>$2 and accepted_at is null`, email, invID)
		if err != nil {
			return out, err
		}
	}
	_, err = tx.Exec(ctx, `update access_requests set status='joined' where email=$1`, email)
	if err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}
func applyAdmissionGrants(ctx context.Context, q *sqlcgen.Queries, principal FederatedPrincipal, externalUserID string, grants AdmissionGrants) error {
	if grants.RecipientEmail != "" {
		if err := trustRecipientInTx(ctx, q, TrustedRecipient{
			OrgID: principal.OrgID, Kind: "email", Destination: grants.RecipientEmail,
			VerifiedBy: principal.ActorID, Source: VerificationSourceIdentityProvider,
		}); err != nil {
			return fmt.Errorf("trust admission email: %w", err)
		}
	}
	switch grants.Plan {
	case "":
	case billingplan.Sandbox:
		// The Clerk user id is the owner anchor billing uses for the same
		// human, so the promotional clock is shared across their workspaces.
		if _, err := activateSandboxPlanInTx(ctx, q, principal.OrgID, externalUserID); err != nil {
			return fmt.Errorf("activate admission plan: %w", err)
		}
	default:
		if err := publishStandardPlanInTx(ctx, q, principal.OrgID, grants.Plan); err != nil {
			return fmt.Errorf("publish admission plan: %w", err)
		}
	}
	_, err := grantMissingAddons(ctx, q, principal.OrgID, grants.Addons)
	return err
}

// grantMissingAddons grants each add-on the live workspace has never held and
// returns the ones it granted.
func grantMissingAddons(ctx context.Context, q *sqlcgen.Queries, orgID string, addons []string) ([]string, error) {
	var granted []string
	for _, addon := range addons {
		n, err := q.GrantEntitlementIfAbsent(ctx, sqlcgen.GrantEntitlementIfAbsentParams{
			ID: ids.New("ent"), OrgID: orgID, Mode: "live", Addon: addon, Plan: admissionEntitlementPlan,
		})
		if err != nil {
			return nil, fmt.Errorf("grant admission %s: %w", addon, err)
		}
		if n > 0 {
			granted = append(granted, addon)
		}
	}
	return granted, nil
}

// GrantMissingAdmissionAddons grants every workspace each admission add-on it
// has never held, so a deployment that starts granting an add-on at admission
// also reaches the workspaces admitted before. It returns the workspaces that
// gained one, for their catalogs to be synced.
func (s *Store) GrantMissingAdmissionAddons(ctx context.Context, addons []string) ([]string, error) {
	if len(addons) == 0 {
		return nil, nil
	}
	orgs, err := s.q.ListOrganizationIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage: list organizations: %w", err)
	}
	var changed []string
	for _, org := range orgs {
		granted, err := grantMissingAddons(ctx, s.q, org, addons)
		if err != nil {
			return changed, fmt.Errorf("storage: %s: %w", org, err)
		}
		if len(granted) > 0 {
			changed = append(changed, org)
		}
	}
	return changed, nil
}

// AdmissionOrganization returns the Clerk org id of a workspace the user
// belongs to, preferring activeOrg so a user in several workspaces sees the
// one their session is on. Empty means the user has no workspace yet.
func (s *Store) AdmissionOrganization(ctx context.Context, userID, activeOrg string) (string, error) {
	var org string
	err := s.pool.QueryRow(ctx, `select f.external_organization_id from federated_users u join federated_organizations f using(provider,organization_id)
 where u.provider='clerk' and u.external_user_id=$1 order by (f.external_organization_id=$2) desc,u.created_at limit 1`, userID, activeOrg).Scan(&org)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return org, err
}
