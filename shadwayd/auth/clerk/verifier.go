package clerkauth

import (
	"context"
	"errors"
	"strings"
	"time"

	clerk "github.com/clerk/clerk-sdk-go/v2"
	clerkjwt "github.com/clerk/clerk-sdk-go/v2/jwt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

var (
	ErrInvalidSession       = errors.New("clerkauth: invalid session")
	ErrOrganizationRequired = errors.New("clerkauth: active organization required")
)

type Verifier struct {
	key               *clerk.JSONWebKey
	authorizedParties map[string]struct{}
}

func NewVerifier(publicKeyPEM string, authorizedParties []string) (*Verifier, error) {
	key, err := clerk.JSONWebKeyFromPEM(publicKeyPEM)
	if err != nil {
		return nil, err
	}
	parties := make(map[string]struct{}, len(authorizedParties))
	for _, party := range authorizedParties {
		if party = strings.TrimSpace(party); party != "" {
			parties[party] = struct{}{}
		}
	}
	return &Verifier{key: key, authorizedParties: parties}, nil
}

func (v *Verifier) Verify(ctx context.Context, token string) (sessionauth.Identity, error) {
	identity, err := v.VerifyIdentity(ctx, token)
	if err != nil {
		return identity, err
	}
	if identity.OrganizationID == "" {
		return sessionauth.Identity{}, ErrOrganizationRequired
	}
	return identity, nil
}

// VerifyIdentity authenticates an admission session before it has a workspace.
func (v *Verifier) VerifyIdentity(ctx context.Context, token string) (sessionauth.Identity, error) {
	claims, err := clerkjwt.Verify(ctx, &clerkjwt.VerifyParams{
		Token: token, JWK: v.key, Leeway: 5 * time.Second,
		AuthorizedPartyHandler: func(party string) bool {
			if party == "" {
				return false
			}
			_, ok := v.authorizedParties[party]
			return ok
		},
	})
	if err != nil || claims.Subject == "" || claims.SessionID == "" {
		return sessionauth.Identity{}, ErrInvalidSession
	}
	name := claims.ActiveOrganizationSlug
	if name == "" {
		name = "Shadway organization"
	}
	return sessionauth.Identity{OrganizationID: claims.ActiveOrganizationID, OrganizationName: name, OrganizationRole: claims.ActiveOrganizationRole, UserID: claims.Subject, SessionID: claims.SessionID, Permissions: append([]string(nil), claims.ActiveOrganizationPermissions...)}, nil
}
