package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// FederatedPrincipal is the durable Shadway identity bound to a verified
// identity-provider organization and user.
type FederatedPrincipal struct {
	OrgID   string
	ActorID string
}

func (s *Store) RecordFederatedWebhookEvent(ctx context.Context, provider, eventID, eventType string, payloadHash []byte) (bool, error) {
	n, err := s.q.RecordFederatedWebhookEvent(ctx, sqlcgen.RecordFederatedWebhookEventParams{Provider: provider, EventID: eventID, EventType: eventType, PayloadSha256: payloadHash})
	if err != nil {
		return false, fmt.Errorf("storage: record %s webhook %s: %w", provider, eventID, err)
	}
	return n == 1, nil
}

// ResolveFederatedPrincipal only resolves an existing Shadway membership.
// Authentication alone must never create a tenant or add a member.
var ErrAccessRequired = errors.New("Shadway access required")

func (s *Store) ResolveFederatedPrincipal(ctx context.Context, provider, externalOrgID, externalUserID, organizationName, displayName, mode, apiVersion string) (FederatedPrincipal, error) {
	var out FederatedPrincipal
	err := s.pool.QueryRow(ctx, `select f.organization_id, u.actor_id from federated_organizations f
 join federated_users u on u.provider=f.provider and u.organization_id=f.organization_id
 where f.provider=$1 and f.external_organization_id=$2 and u.external_user_id=$3`, provider, externalOrgID, externalUserID).Scan(&out.OrgID, &out.ActorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrAccessRequired
	}
	return out, err
}

// provisionFederated runs only inside an authorized admission transaction.
func provisionFederated(ctx context.Context, q *sqlcgen.Queries, provider, externalOrgID, externalUserID, organizationName, displayName, mode, apiVersion string) (FederatedPrincipal, error) {
	if provider == "" || externalOrgID == "" || externalUserID == "" || (mode != "live" && mode != "test") {
		return FederatedPrincipal{}, errors.New("storage: incomplete verified identity")
	}
	var out FederatedPrincipal
	err := func() error {
		if err := q.LockFederatedOrganization(ctx, sqlcgen.LockFederatedOrganizationParams{Column1: &provider, Column2: &externalOrgID}); err != nil {
			return err
		}
		org, err := q.GetFederatedOrganization(ctx, sqlcgen.GetFederatedOrganizationParams{Provider: provider, ExternalOrganizationID: externalOrgID})
		if errors.Is(err, pgx.ErrNoRows) {
			orgID := ids.New("org")
			if err := q.InsertOrganization(ctx, sqlcgen.InsertOrganizationParams{ID: orgID, Name: organizationName, DefaultApiVersion: apiVersion, Metadata: []byte("{}")}); err != nil {
				return err
			}
			if err := q.InsertFederatedOrganization(ctx, sqlcgen.InsertFederatedOrganizationParams{Provider: provider, ExternalOrganizationID: externalOrgID, OrganizationID: orgID}); err != nil {
				return err
			}
			org.ID = orgID
		} else if err != nil {
			return err
		}

		actorID, err := q.GetFederatedUserActor(ctx, sqlcgen.GetFederatedUserActorParams{Provider: provider, ExternalUserID: externalUserID, OrganizationID: org.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			actorID = ids.New("act")
			if err := q.MintFederatedHumanActor(ctx, sqlcgen.MintFederatedHumanActorParams{ID: actorID, OrgID: org.ID, Mode: mode, DisplayName: displayName}); err != nil {
				return err
			}
			if err := q.InsertFederatedUser(ctx, sqlcgen.InsertFederatedUserParams{Provider: provider, ExternalUserID: externalUserID, OrganizationID: org.ID, ActorID: actorID}); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		out = FederatedPrincipal{OrgID: org.ID, ActorID: actorID}
		return nil
	}()
	if err != nil {
		return FederatedPrincipal{}, fmt.Errorf("storage: resolve %s principal: %w", provider, err)
	}
	return out, nil
}

// ExternalOrganizationID returns the identity provider's id for a Shadway
// organization, or ErrNotFound when the organization isn't federated with it.
func (s *Store) ExternalOrganizationID(ctx context.Context, provider, orgID string) (string, error) {
	id, err := s.q.GetExternalOrganizationID(ctx, sqlcgen.GetExternalOrganizationIDParams{Provider: provider, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: %s organization for %s: %w", provider, orgID, err)
	}
	return id, nil
}

// UnnamedPerson is a person still named by their sign-in user id.
type UnnamedPerson struct {
	ActorID string
	UserID  string
}

// UnnamedPeople lists the provider's people whose name is still their user
// id, which admission stored before it looked names up.
func (s *Store) UnnamedPeople(ctx context.Context, provider string) ([]UnnamedPerson, error) {
	rows, err := s.q.UnnamedFederatedActors(ctx, provider)
	if err != nil {
		return nil, fmt.Errorf("storage: unnamed people: %w", err)
	}
	out := make([]UnnamedPerson, len(rows))
	for i, r := range rows {
		out[i] = UnnamedPerson{ActorID: r.ActorID, UserID: r.UserID}
	}
	return out, nil
}

// RenamePerson sets the name a person's actor is shown by.
func (s *Store) RenamePerson(ctx context.Context, actorID, name string) error {
	if err := s.q.RenameFederatedActor(ctx, sqlcgen.RenameFederatedActorParams{ID: actorID, DisplayName: name}); err != nil {
		return fmt.Errorf("storage: rename person %s: %w", actorID, err)
	}
	return nil
}
