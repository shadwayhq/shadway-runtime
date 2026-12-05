package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// protectedVault is the slice of the protected store the service uses: resolve or
// create a principal's subject, capture and manage values, and read policy and
// audit. *protectedstore.Store satisfies it; the interface keeps the service
// testable without a live protected pool and documents exactly what it may reach.
type protectedVault interface {
	SubjectsForActor(ctx context.Context, orgID, actorID string) ([]protectedstore.Subject, error)
	ResolvePersonalSubject(ctx context.Context, orgID, actorID string) (protectedstore.Subject, error)
	CreateSubject(ctx context.Context, orgID, kind, displayName string) (protectedstore.Subject, error)
	AddMembership(ctx context.Context, subjectID, actorID, role string) error
	PutValue(ctx context.Context, p protectedstore.PutValueParams) (protectedstore.ValueMeta, error)
	MintAliases(ctx context.Context, orgID, mode, taskID string, subjectIDs []string) ([]protectedstore.AliasRef, error)
	ListInventory(ctx context.Context, mode string, subjectIDs []string, afterCreated *time.Time, afterID *string, limit int32) ([]protectedstore.SlotMeta, error)
	DeleteValue(ctx context.Context, orgID, mode, valueID, actorID string) error
	AddConsentRule(ctx context.Context, p protectedstore.AddConsentRuleParams) (protectedstore.ConsentRule, error)
	ListConsentRules(ctx context.Context, orgID, mode string, subjectIDs []string, afterCreated *time.Time, afterID *string, limit int32) ([]protectedstore.ConsentRule, error)
	RevokeConsentRule(ctx context.Context, orgID, mode, ruleID, actorID string) error
	ListAccessEvents(ctx context.Context, orgID, mode, valueID, actorID string, afterCreated *time.Time, afterID *string, limit int32) ([]protectedstore.AccessEvent, error)
	MetaScoped(ctx context.Context, orgID, mode, valueID, actorID string) (protectedstore.ValueMeta, error)
}

// Protected is the use-case layer over the isolated protected store: capturing a
// value on a person's behalf, listing their inventory, revoking it, and managing
// the standing consent that governs its disclosure. It never returns a value: the
// only path from ciphertext to a sink is the broker, and nothing here calls it.
//
// A person's protected values hang off a subject. The service resolves the
// principal to their subject and creates one on first capture, so a caller works
// in terms of the authenticated actor and never has to know a subject id.
type Protected struct {
	vault protectedVault
	now   func() time.Time
}

// NewProtected builds the protected-data use-cases over the store.
func NewProtected(store protectedVault, now func() time.Time) *Protected {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &Protected{vault: store, now: now}
}

// CaptureParams is a request to vault one value for the authenticated principal.
type CaptureParams struct {
	OrgID   string
	Mode    string
	ActorID string
	Slot    protecteddata.SlotKey
	Kind    protecteddata.Kind
	// Plaintext is the value. The caller owns it; Capture does not retain it.
	Plaintext []byte
	// Display is the optional masked form (last4, issuer) a person may be shown.
	Display []byte
	// Once marks a transient capture: the value is stored with a short expiry so
	// the retention sweeper reclaims it, for a value needed for one task rather
	// than kept on file. A durable capture leaves ExpiresAt unset.
	Once bool
}

// onceLifetime bounds a transient ("save: once") capture. It is long enough to
// outlast the task that needs the value across a sleep, short enough that a value
// meant for one use does not linger.
const onceLifetime = 24 * time.Hour

// Errors the protected capture path returns for a payment instrument. They are
// sentinels because the API layer turns each into a specific invalid-parameter
// response, and because the card-number refusal in particular is a compliance
// boundary a caller must be able to match on rather than parse out of a string.
var (
	// ErrCardNumberRefused reports that a capture carried something card-shaped.
	// Shadway stores a reference to a credential the PSP holds, never the
	// credential, so accepting a PAN would pull the whole system into the
	// cardholder data environment. The rejected value is never echoed, logged, or
	// named in the error.
	ErrCardNumberRefused = errors.New("service: a payment instrument must be a processor reference, not a card number")
	// ErrPaymentDisplayRequired reports that a payment instrument arrived without
	// the masked display the PSP supplies (brand and last4). Without it the model
	// and the person have nothing to reason over, since the stored value is an
	// opaque reference and deriving a mask from it would be meaningless.
	ErrPaymentDisplayRequired = errors.New("service: a payment instrument needs a display such as \"Visa •••• 4242\"")
	// ErrPaymentInstrumentNotEnterable reports an attempt to vault a payment
	// instrument through the human-input path. A payment instrument can only come
	// from the PSP capture flow; a value a person typed into a conversation is by
	// definition not a processor reference, and treating it as one would mean
	// accepting cardholder data through the back door.
	ErrPaymentInstrumentNotEnterable = errors.New("service: a payment instrument cannot be entered as an answer; capture it through the payment processor")
)

// Capture vaults a value under the principal's subject, creating the subject on
// first use, and returns its metadata. It never echoes the value back.
func (s *Protected) Capture(ctx context.Context, p CaptureParams) (protectedstore.ValueMeta, error) {
	if p.Kind == protecteddata.KindPaymentInstrument {
		if protecteddata.LooksLikeCardNumber(p.Plaintext) {
			return protectedstore.ValueMeta{}, ErrCardNumberRefused
		}
		if len(bytes.TrimSpace(p.Display)) == 0 {
			return protectedstore.ValueMeta{}, ErrPaymentDisplayRequired
		}
	}
	subjectID, err := s.resolveOrCreateSubject(ctx, p.OrgID, p.ActorID)
	if err != nil {
		return protectedstore.ValueMeta{}, err
	}
	put := protectedstore.PutValueParams{
		OrgID: p.OrgID, Mode: p.Mode, SubjectID: subjectID,
		SlotKey: p.Slot, Kind: p.Kind, Plaintext: p.Plaintext, Display: p.Display,
		ActorID: p.ActorID,
	}
	if p.Once {
		put.ExpiresAt = s.now().Add(onceLifetime)
	}
	return s.vault.PutValue(ctx, put)
}

// InventoryPage is one page of a principal's masked slots plus whether more
// follow and the resume cursor.
type InventoryPage struct {
	Slots      []protectedstore.SlotMeta
	HasMore    bool
	NextCursor string
}

// VaultedInput is the model-safe result of vaulting a protected answer a human
// supplied at an input request: the task-scoped alias the model may name, the
// masked form it may reason over, and the slot the value was filed under. It
// carries no value and no ciphertext.
type VaultedInput struct {
	Alias  string
	Masked string
	Slot   string
}

// VaultInput files a protected answer under the principal's subject and returns a
// reference to it, never the value. It is the approval path's door into the
// protected store: a human answered a request for their SSN or member id, and the
// value must land in the vault (durable, encrypted) rather than the one-shot
// secret store, with the model learning only a masked fact and an alias.
//
// The alias is minted for taskID, so it matches the one the inventory step mints
// for the same slot (MintAliases preserves an existing binding), and the resumed
// plan sees a single stable handle.
func (s *Protected) VaultInput(
	ctx context.Context,
	orgID, mode, actorID, taskID string,
	slot protecteddata.SlotKey,
	kind protecteddata.Kind,
	plaintext []byte,
) (VaultedInput, error) {
	if kind == protecteddata.KindPaymentInstrument {
		return VaultedInput{}, ErrPaymentInstrumentNotEnterable
	}
	subjectID, err := s.resolveOrCreateSubject(ctx, orgID, actorID)
	if err != nil {
		return VaultedInput{}, err
	}
	masked := maskValue(kind, plaintext)
	if _, err := s.vault.PutValue(ctx, protectedstore.PutValueParams{
		OrgID: orgID, Mode: mode, SubjectID: subjectID,
		SlotKey: slot, Kind: kind, Plaintext: plaintext, Display: masked,
		ActorID: actorID, VerifiedAt: s.now(),
	}); err != nil {
		return VaultedInput{}, err
	}
	refs, err := s.vault.MintAliases(ctx, orgID, mode, taskID, []string{subjectID})
	if err != nil {
		return VaultedInput{}, err
	}
	for _, ref := range refs {
		if ref.SlotKey == slot.String() {
			return VaultedInput{Alias: ref.Alias, Masked: string(masked), Slot: slot.String()}, nil
		}
	}
	return VaultedInput{}, fmt.Errorf("service: vault input: no alias minted for slot %q", slot)
}

// maskValue derives the masked form a person and the model may see for a vaulted
// value. It shows the last four characters for an identifier and a generic label
// for a document, so the model can reason ("the SSN ending 6789") without ever
// holding the value. This is display generation, the same masked form the capture
// API stores, not a disclosure.
func maskValue(kind protecteddata.Kind, plaintext []byte) []byte {
	if kind == protecteddata.KindDocument {
		return []byte("[document on file]")
	}
	trimmed := bytes.TrimSpace(plaintext)
	n := 4
	if len(trimmed) < n {
		n = len(trimmed)
	}
	return append([]byte("••••"), trimmed[len(trimmed)-n:]...)
}

// Inventory returns one page of the principal's slots, each with its masked value
// metadata, newest first. It is the masked, model-safe view the Permissions and
// inventory surfaces render; it carries no ciphertext and no value.
func (s *Protected) Inventory(ctx context.Context, orgID, mode, actorID string, limit int, after string) (InventoryPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return InventoryPage{}, err
	}
	subjectIDs, err := s.subjectIDs(ctx, orgID, actorID)
	if err != nil {
		return InventoryPage{}, err
	}
	rows, err := s.vault.ListInventory(ctx, mode, subjectIDs, afterCreated, afterID, int32(limit+1))
	if err != nil {
		return InventoryPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(sm protectedstore.SlotMeta) (time.Time, string) {
		return sm.Current.CreatedAt, sm.Current.ID
	})
	return InventoryPage{Slots: page, HasMore: hasMore, NextCursor: next}, nil
}

// Value returns one protected value's masked metadata, scoped to the caller's
// tenant. A value that belongs to another tenant, or none at all, is reported as
// ErrNotFound: the scoping happens in the store's query, so existence never
// leaks across tenants.
func (s *Protected) Value(ctx context.Context, orgID, mode, valueID, actorID string) (protectedstore.ValueMeta, error) {
	meta, err := s.vault.MetaScoped(ctx, orgID, mode, valueID, actorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return protectedstore.ValueMeta{}, storage.ErrNotFound
	}
	if err != nil {
		return protectedstore.ValueMeta{}, err
	}
	return meta, nil
}

// Delete crypto-erases a value the principal owns.
func (s *Protected) Delete(ctx context.Context, orgID, mode, valueID, actorID string) error {
	return s.vault.DeleteValue(ctx, orgID, mode, valueID, actorID)
}

// AddConsentRule records a standing permission for the principal's subject. It
// resolves the subject the same way Capture does, so a person grants consent in
// terms of a slot they hold without naming a subject.
func (s *Protected) AddConsentRule(ctx context.Context, orgID, mode, actorID string, p protectedstore.AddConsentRuleParams) (protectedstore.ConsentRule, error) {
	subjectID, err := s.resolveOrCreateSubject(ctx, orgID, actorID)
	if err != nil {
		return protectedstore.ConsentRule{}, err
	}
	p.OrgID, p.Mode, p.SubjectID, p.CreatedBy = orgID, mode, subjectID, actorID
	return s.vault.AddConsentRule(ctx, p)
}

// ConsentRulePage is one page of a principal's standing permissions plus whether
// more follow and the resume cursor.
type ConsentRulePage struct {
	Rules      []protectedstore.ConsentRule
	HasMore    bool
	NextCursor string
}

// ListConsentRules returns one page of the principal's standing permissions across
// their subjects, newest first.
func (s *Protected) ListConsentRules(ctx context.Context, orgID, mode, actorID string, limit int, after string) (ConsentRulePage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return ConsentRulePage{}, err
	}
	subjectIDs, err := s.subjectIDs(ctx, orgID, actorID)
	if err != nil {
		return ConsentRulePage{}, err
	}
	rows, err := s.vault.ListConsentRules(ctx, orgID, mode, subjectIDs, afterCreated, afterID, int32(limit+1))
	if err != nil {
		return ConsentRulePage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(r protectedstore.ConsentRule) (time.Time, string) {
		return r.CreatedAt, r.ID
	})
	return ConsentRulePage{Rules: page, HasMore: hasMore, NextCursor: next}, nil
}

// RevokeConsentRule retires a standing permission, scoped to the principal's org.
func (s *Protected) RevokeConsentRule(ctx context.Context, orgID, mode, ruleID, actorID string) error {
	return s.vault.RevokeConsentRule(ctx, orgID, mode, ruleID, actorID)
}

// AccessPage is one page of a value's audit trail plus whether more follow and the
// resume cursor.
type AccessPage struct {
	Events     []protectedstore.AccessEvent
	HasMore    bool
	NextCursor string
}

// Access returns one page of a value's audit trail, newest first, scoped to the
// principal's org.
func (s *Protected) Access(ctx context.Context, orgID, mode, valueID, actorID string, limit int, after string) (AccessPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return AccessPage{}, err
	}
	rows, err := s.vault.ListAccessEvents(ctx, orgID, mode, valueID, actorID, afterCreated, afterID, int32(limit+1))
	if err != nil {
		return AccessPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(e protectedstore.AccessEvent) (time.Time, string) {
		return e.CreatedAt, e.ID
	})
	return AccessPage{Events: page, HasMore: hasMore, NextCursor: next}, nil
}

// subjectIDs returns the ids of the subjects the actor holds values under. An
// actor with no subject yet gets an empty list, which lists cleanly as no rows
// rather than an error.
func (s *Protected) subjectIDs(ctx context.Context, orgID, actorID string) ([]string, error) {
	personal, err := s.vault.ResolvePersonalSubject(ctx, orgID, actorID)
	if err != nil {
		return nil, err
	}
	subjects, err := s.vault.SubjectsForActor(ctx, orgID, actorID)
	if err != nil {
		return nil, err
	}
	ids := []string{personal.ID}
	for _, subj := range subjects {
		if subj.ID != personal.ID {
			ids = append(ids, subj.ID)
		}
	}
	return ids, nil
}

// resolveOrCreateSubject returns the subject that holds the actor's protected
// values, creating it (and the actor's owner membership) the first time. A person
// has one subject for their own values; a household or business subject shared
// across actors is created explicitly, out of band, not here.
func (s *Protected) resolveOrCreateSubject(ctx context.Context, orgID, actorID string) (string, error) {
	subj, err := s.vault.ResolvePersonalSubject(ctx, orgID, actorID)
	if err != nil {
		return "", err
	}
	return subj.ID, nil
}
