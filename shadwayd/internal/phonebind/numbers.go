package phonebind

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/nyaruka/phonenumbers/v2"
	"github.com/nyaruka/phonenumbers/v2/geocoding"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind/telnyxsupply"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// maxGreetingRunes bounds what Shadway says first on a number, matching the
// store's check.
const maxGreetingRunes = 300

// callerNamePattern is what carriers accept as a caller name: letters, digits
// and spaces, at most 15.
var callerNamePattern = regexp.MustCompile(`^[A-Za-z0-9 ]{1,15}$`)

// ErrNumberInvalid is a number change the runtime cannot honor; the wrapped
// message says what to fix.
var ErrNumberInvalid = errors.New("phonebind: invalid number settings")

// NumberOffer is a number a workspace could get now.
type NumberOffer struct {
	E164     string
	Locality string
	Region   string
	Type     string
}

// SearchNumbers lists numbers for sale near an area code, or toll-free ones.
func (b *Binding) SearchNumbers(ctx context.Context, areaCode, locality, kind string) ([]NumberOffer, error) {
	offers, err := b.provisioner.supply.Offers(ctx, telnyxsupply.OfferQuery{AreaCode: areaCode, Locality: locality, Type: kind})
	if err != nil {
		return nil, fmt.Errorf("phonebind: search numbers: %w", err)
	}
	out := make([]NumberOffer, len(offers))
	for i, o := range offers {
		out[i] = NumberOffer{E164: o.PhoneNumber, Locality: o.Locality, Region: o.Region, Type: o.Type}
	}
	return out, nil
}

// NumberPurchase is a number a person picked, and the name it should show as.
type NumberPurchase struct {
	E164        string
	AreaCode    string
	DisplayName string
}

// BuyNumber buys the number a person picked from a search (or the first one
// near AreaCode when none was picked) and gives it its profile. The caller
// name only applies to local numbers; carriers do not list one for toll-free.
func (b *Binding) BuyNumber(ctx context.Context, orgID, mode string, p NumberPurchase, quota int) (storage.PhoneNumber, error) {
	name := strings.TrimSpace(p.DisplayName)
	if name != "" && !callerNamePattern.MatchString(name) {
		return storage.PhoneNumber{}, fmt.Errorf("%w: a caller name is up to 15 letters, numbers and spaces", ErrNumberInvalid)
	}
	attrs := provisionAttrs{Country: "US", AreaCode: p.AreaCode, E164: p.E164, DisplayName: name, NumberType: numberType(p.E164)}
	attrs.Locality, attrs.Region = numberPlace(p.E164)
	return b.pool.Provision(ctx, orgID, mode, attrs, quota)
}

// NumberChange is a partial update to a number's profile; nil fields keep
// their value.
type NumberChange struct {
	DisplayName *string
	Default     *bool
	InboundMode *string
	Greeting    *string
}

// UpdateNumber changes a number's profile. A new caller name is listed with
// carriers at once and shows as pending until they pick it up.
func (b *Binding) UpdateNumber(ctx context.Context, orgID, mode, id string, c NumberChange) (storage.PhoneNumber, error) {
	pn, err := b.store.GetPhoneNumber(ctx, id, orgID, mode)
	if err != nil {
		return storage.PhoneNumber{}, err
	}
	if pn.AssignmentStatus == storage.PhoneReleased {
		return storage.PhoneNumber{}, storage.ErrNotFound
	}
	profile := storage.PhoneNumberProfile{
		DisplayName: pn.DisplayName, DisplayNameStatus: pn.DisplayNameStatus,
		InboundMode: pn.InboundMode, Greeting: pn.Greeting,
		NumberType: pn.NumberType, Locality: pn.Locality, Region: pn.Region,
	}
	if c.InboundMode != nil {
		if *c.InboundMode != storage.InboundAnswer && *c.InboundMode != storage.InboundVoicemail {
			return storage.PhoneNumber{}, fmt.Errorf("%w: choose answer or voicemail", ErrNumberInvalid)
		}
		profile.InboundMode = *c.InboundMode
	}
	if c.Greeting != nil {
		g := strings.TrimSpace(*c.Greeting)
		if len([]rune(g)) > maxGreetingRunes {
			return storage.PhoneNumber{}, fmt.Errorf("%w: keep the greeting under 300 characters", ErrNumberInvalid)
		}
		profile.Greeting = g
	}
	if c.DisplayName != nil {
		name := strings.TrimSpace(*c.DisplayName)
		if name != "" && !callerNamePattern.MatchString(name) {
			return storage.PhoneNumber{}, fmt.Errorf("%w: a caller name is up to 15 letters, numbers and spaces", ErrNumberInvalid)
		}
		if name != "" && pn.NumberType == "toll_free" {
			return storage.PhoneNumber{}, fmt.Errorf("%w: toll-free numbers can't show a caller name", ErrNumberInvalid)
		}
		if name != pn.DisplayName {
			if err := b.listCallerName(ctx, pn.E164, name); err != nil {
				return storage.PhoneNumber{}, err
			}
			profile.DisplayName, profile.DisplayNameStatus = name, storage.DisplayNamePending
			if name == "" {
				profile.DisplayNameStatus = storage.DisplayNameNone
			}
		}
	}
	if pn, err = b.store.UpdatePhoneNumberProfile(ctx, id, orgID, mode, profile); err != nil {
		return storage.PhoneNumber{}, err
	}
	if c.Default != nil && *c.Default && !pn.IsDefault {
		return b.store.SetDefaultPhoneNumber(ctx, id, orgID, mode)
	}
	return pn, nil
}

// listCallerName sends a caller name to the carrier listing for a number the
// account holds.
func (b *Binding) listCallerName(ctx context.Context, e164, name string) error {
	owned, err := b.provisioner.supply.FindOwnedByE164(ctx, e164)
	if err != nil {
		return fmt.Errorf("phonebind: look up %s: %w", e164, err)
	}
	if owned.ID == "" {
		return fmt.Errorf("phonebind: %s is not held by the account", e164)
	}
	if err := b.provisioner.supply.SetCallerName(ctx, owned.ID, name); err != nil {
		return fmt.Errorf("phonebind: list caller name for %s: %w", e164, err)
	}
	return nil
}

// numberType tells a toll-free number from a local one by its prefix.
func numberType(e164 string) string {
	num, err := phonenumbers.Parse(e164, "US")
	if err == nil && phonenumbers.GetNumberType(num) == phonenumbers.TOLL_FREE {
		return "toll_free"
	}
	return "local"
}

// numberPlace is where a number rings, as "San Francisco" and "CA". It comes
// from the number itself, never from what a client sent.
func numberPlace(e164 string) (string, string) {
	num, err := phonenumbers.Parse(e164, "US")
	if err != nil {
		return "", ""
	}
	desc, err := geocoding.GetDescriptionForNumber(num, "en")
	if err != nil || desc == "" {
		return "", ""
	}
	city, state, found := strings.Cut(desc, ", ")
	if !found {
		return "", desc
	}
	return city, state
}
