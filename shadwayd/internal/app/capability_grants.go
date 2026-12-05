package app

import (
	"context"
	"errors"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/browserbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/emailbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailboxbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/smsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// CheckCapabilityGrant diagnoses known managed grants before mandate creation
// or amendment. Unknown/custom actions retain normal catalog validation; a typo
// must not be misreported as a billing or catalog synchronization problem.
func (a *phoneCapabilities) CheckCapabilityGrant(ctx context.Context, orgID, mode, name string) error {
	family, _, dotted := strings.Cut(name, ".")
	var vocab shadway.Vocabulary
	switch family {
	case "email":
		vocab = emailbind.Vocabulary()
	case "mailbox":
		vocab = mailboxbind.Vocabulary()
	case "phone":
		vocab = phonebind.Vocabulary()
	case "sms":
		vocab = smsbind.Vocabulary()
	case "browser":
		vocab = browserbind.Vocabulary()
	default:
		return nil
	}
	if dotted {
		if _, known := vocab.Spec(name); !known {
			return nil
		}
	}
	unavailable := func(reason service.CapabilityAvailabilityReason) error {
		return &service.CapabilityAvailabilityError{Name: name, Reason: reason}
	}
	if _, ok := a.channels.Lookup(family); !ok {
		return unavailable(service.CapabilityProviderMissing)
	}
	ent, err := a.store.GetEntitlement(ctx, orgID, mode, family)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && ent.Status != storage.EntitlementActive) {
		return unavailable(service.CapabilityNotEnabled)
	}
	if err != nil {
		return err
	}
	caps, err := service.ResolveCapabilityGrant(ctx, a.store, orgID, mode, name)
	var unknown *service.CapabilityUnknownError
	if errors.As(err, &unknown) {
		// A family with cataloged but deliberately disabled actions is not a
		// missing-catalog incident. Exact action lookups already distinguish it.
		if !dotted {
			for _, spec := range vocab.Specs() {
				_, lookupErr := a.store.GetCapabilityByName(ctx, spec.Name, orgID, mode)
				if lookupErr == nil {
					return unavailable(service.CapabilityActionUnavailable)
				}
				if !errors.Is(lookupErr, storage.ErrNotFound) {
					return lookupErr
				}
			}
		}
		return unavailable(service.CapabilityCatalogMissing)
	}
	if err != nil {
		return err
	}
	for _, c := range caps {
		if c.Status != "active" || c.ExecutionMode != "available" {
			return unavailable(service.CapabilityActionUnavailable)
		}
	}
	return nil
}
