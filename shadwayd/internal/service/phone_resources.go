package service

import (
	"context"
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// PhoneNumberPool is the number-lifecycle port the phone binding implements. It
// is an interface so the service does not pull the vendor clients into its own
// dependency set — only the two operations that change provider-side state.
type PhoneNumberPool interface {
	// ProvisionNumber adds a number to the pool. A non-empty e164 adopts that
	// exact already-owned number instead of searching for a new one.
	ProvisionNumber(ctx context.Context, orgID, mode, country, areaCode, e164 string, quota int) (storage.PhoneNumber, error)
	ReleaseNumber(ctx context.Context, orgID, mode, id string) (storage.PhoneNumber, error)
}

// PhoneResources is the use-case layer behind the /v1/resources/phone endpoints:
// provision a number into the pool, list and read the pool, and permanently
// release a number. Listing and reads go straight to storage; the two
// state-changing operations go through the pool, which drives the vendors.
type PhoneResources struct {
	store *storage.Store
	pool  PhoneNumberPool
	shop  PhoneNumberShop
	quota int
}

// NewPhoneResources builds the service. quota is the tenant number ceiling
// applied on provision (0 = unmetered).
func NewPhoneResources(store *storage.Store, pool PhoneNumberPool, quota int) *PhoneResources {
	return &PhoneResources{store: store, pool: pool, quota: quota}
}

// Create provisions a new number into the pool, unassigned. A non-empty e164
// adopts that exact already-owned number.
func (s *PhoneResources) Create(ctx context.Context, orgID, mode, country, areaCode, e164 string) (storage.PhoneNumber, error) {
	return s.pool.ProvisionNumber(ctx, orgID, mode, country, areaCode, e164, s.quota)
}

// Get reads one number within a tenant scope.
func (s *PhoneResources) Get(ctx context.Context, orgID, mode, id string) (storage.PhoneNumber, error) {
	return s.store.GetPhoneNumber(ctx, id, orgID, mode)
}

// Release permanently returns a number to the provider.
func (s *PhoneResources) Release(ctx context.Context, orgID, mode, id string) (storage.PhoneNumber, error) {
	return s.pool.ReleaseNumber(ctx, orgID, mode, id)
}

// PhoneNumberPage is one page of numbers plus the cursor to resume after.
type PhoneNumberPage struct {
	Numbers    []storage.PhoneNumber
	HasMore    bool
	NextCursor string
}

// List returns a page of the tenant's numbers, newest first.
func (s *PhoneResources) List(ctx context.Context, orgID, mode string, limit int, after string) (PhoneNumberPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return PhoneNumberPage{}, err
	}
	rows, err := s.store.ListPhoneNumbers(ctx, orgID, mode, nil, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return PhoneNumberPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(pn storage.PhoneNumber) (time.Time, string) {
		return pn.CreatedAt, pn.ID
	})
	return PhoneNumberPage{Numbers: page, HasMore: hasMore, NextCursor: next}, nil
}

// PhoneNumberOffer is a number a workspace could get now.
type PhoneNumberOffer struct {
	E164     string
	Locality string
	Region   string
	Type     string
}

// PhoneNumberPurchase is the number a person picked and the name it shows as.
type PhoneNumberPurchase struct {
	E164        string
	AreaCode    string
	DisplayName string
}

// PhoneNumberChange is a partial update to a number's profile; nil fields
// keep their value.
type PhoneNumberChange struct {
	DisplayName *string
	Default     *bool
	InboundMode *string
	Greeting    *string
}

// PhoneNumberShop is the part of the number lifecycle a person drives from
// the numbers page: search what is for sale, buy a picked number with its
// profile, and change a number's profile.
type PhoneNumberShop interface {
	SearchNumbers(ctx context.Context, areaCode, locality, kind string) ([]PhoneNumberOffer, error)
	BuyNumber(ctx context.Context, orgID, mode string, p PhoneNumberPurchase, quota int) (storage.PhoneNumber, error)
	UpdateNumber(ctx context.Context, orgID, mode, id string, c PhoneNumberChange) (storage.PhoneNumber, error)
}

// ErrPhoneShopUnavailable means the deployment cannot search for or buy
// specific numbers.
var ErrPhoneShopUnavailable = errors.New("service: number search unavailable")

// WithShop lets the service search, buy picked numbers and edit profiles.
func (s *PhoneResources) WithShop(shop PhoneNumberShop) *PhoneResources {
	s.shop = shop
	return s
}

// Search lists numbers for sale near an area code, or toll-free ones.
func (s *PhoneResources) Search(ctx context.Context, areaCode, locality, kind string) ([]PhoneNumberOffer, error) {
	if s.shop == nil {
		return nil, ErrPhoneShopUnavailable
	}
	return s.shop.SearchNumbers(ctx, areaCode, locality, kind)
}

// Buy buys the number a person picked and gives it its profile. Without a
// shop it falls back to the first number near the area code.
func (s *PhoneResources) Buy(ctx context.Context, orgID, mode string, p PhoneNumberPurchase) (storage.PhoneNumber, error) {
	if s.shop == nil {
		return s.Create(ctx, orgID, mode, "US", p.AreaCode, p.E164)
	}
	return s.shop.BuyNumber(ctx, orgID, mode, p, s.quota)
}

// Update changes a number's profile.
func (s *PhoneResources) Update(ctx context.Context, orgID, mode, id string, c PhoneNumberChange) (storage.PhoneNumber, error) {
	if s.shop == nil {
		return storage.PhoneNumber{}, ErrPhoneShopUnavailable
	}
	return s.shop.UpdateNumber(ctx, orgID, mode, id, c)
}
