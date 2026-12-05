package phonebind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind/telnyxsupply"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// provisionAttrs is the operator/converger-supplied request shape for a
// phone_number: the country and area code to search Telnyx within, or an exact
// already-owned E.164 to adopt instead of searching.
type provisionAttrs struct {
	Country  string `json:"country,omitempty"`
	AreaCode string `json:"area_code,omitempty"`
	// E164 buys this exact number, one a search just offered. A number the
	// account already holds is refused: the account is shared across
	// deployments, so holding a number does not make it this workspace's.
	E164 string `json:"e164,omitempty"`
	// DisplayName, NumberType, Locality and Region are the profile the number
	// gets once bought: the name it shows as and where it rings.
	DisplayName string `json:"display_name,omitempty"`
	NumberType  string `json:"number_type,omitempty"`
	Locality    string `json:"locality,omitempty"`
	Region      string `json:"region,omitempty"`
}

// parkedOrder is what a phone_number row carries while its Telnyx order
// activates: the request it was made from, so the profile survives the wait,
// and the fact that the order was placed. The row has no supplier id yet, so
// the service re-drives it through Provision rather than Repair; OrderPlaced is
// what keeps that retry from ordering the number a second time.
type parkedOrder struct {
	provisionAttrs
	OrderPlaced bool      `json:"order_placed,omitempty"`
	OrderID     string    `json:"order_id,omitempty"`
	PlacedAt    time.Time `json:"placed_at,omitempty"`
}

// orderWait is how long a placed Telnyx order may stay unseen on the account
// before the provision fails. Orders land in minutes; one still missing after a
// day, or one whose id was never recorded and so can't be asked about, is not
// coming.
const orderWait = 24 * time.Hour

// ErrNumberTaken means the number asked for is no longer for sale: someone
// bought it since the search, or the account already holds it.
var ErrNumberTaken = errors.New("phonebind: number is not available")

// storedAttrs is the non-secret attribute set a settled phone_number carries.
// SupplierID is the Telnyx phone-number configuration id the number is released
// by; it can lag the E.164 when an order settles asynchronously (Repair
// backfills it).
type storedAttrs struct {
	E164       string `json:"e164"`
	Country    string `json:"country,omitempty"`
	AreaCode   string `json:"area_code,omitempty"`
	SupplierID string `json:"supplier_id,omitempty"`
}

// credentials is the sealed credential payload the resolver opens at execution:
// the packed calling identity. The Retell API key is the deployment key held by
// the channel, never sealed per-resource.
type credentials struct {
	Ref string `json:"ref"`
}

// Provisioner drives phone_number resources: it buys a number at Telnyx and
// imports it into Retell. It is the only shadwayd code that imports the phone
// provider's import lifecycle and holds the Telnyx client, so both vendors stay
// confined to this package.
type Provisioner struct {
	provider *phone.Provider
	supply   numberSupply
	store    *storage.Store
	clock    shadway.Clock
	cfg      Config
}

var _ provisioning.Provisioner = (*Provisioner)(nil)

// Provision buys a number and imports it into Retell, in a crash-safe order:
// choose the E.164 and persist the pool row BEFORE the Telnyx order, so a
// crash after ordering adopts the exact number by E.164 rather than buying a
// second one. The number is imported agentless (bound later by the converger)
// and the pool row settles available.
func (p *Provisioner) Provision(ctx context.Context, req provisioning.ProvisionRequest) (provisioning.Resource, error) {
	var parked parkedOrder
	if err := unmarshalAttrs(req.Attributes, &parked); err != nil {
		return provisioning.Resource{}, err
	}
	attrs := parked.provisionAttrs

	pn, e164, err := p.candidate(ctx, req, attrs)
	if err != nil {
		return provisioning.Resource{}, err
	}

	// Adopt an already-owned number (a replay or a crash after ordering), else
	// order the exact E.164 — attached to the voice connection and messaging
	// profile in the same Telnyx call. An order still activating parks the row
	// pending with the E.164 and the placed order recorded, so the retry looks
	// the number up instead of ordering it again.
	acquired, err := p.acquireNumber(ctx, e164, parked)
	if errors.Is(err, telnyxsupply.ErrOrderPending) {
		parked.E164, parked.OrderPlaced = e164, true
		if parked.PlacedAt.IsZero() {
			parked.PlacedAt = p.clock.Now().UTC()
		}
		if acquired.OrderID != "" {
			parked.OrderID = acquired.OrderID
		}
		res := p.resourceFrom("", e164, attrs)
		res.Attributes, _ = json.Marshal(parked)
		return res, fmt.Errorf("provision phone number: %w: %w", err, provisioning.ErrPending)
	}
	if err != nil {
		return provisioning.Resource{}, fmt.Errorf("provision phone number: %w", err)
	}
	supplierID := acquired.ID

	// Import into Retell with no agents bound. A transient import failure after the
	// number is bought parks the row pending so the reconciler re-drives it (the
	// number is adopted, not re-bought); money is already spent, so we must finish.
	if _, err := p.provider.ImportNumber(ctx, phone.NumberImport{
		E164:              e164,
		TerminationURI:    p.cfg.SIPTerminationURI,
		SIPUsername:       p.cfg.SIPUsername,
		SIPPassword:       p.cfg.SIPPassword,
		InboundWebhookURL: p.inboundWebhookURL(),
		Nickname:          "shadway-" + req.OrgID,
	}); err != nil {
		return p.resourceFrom(supplierID, e164, attrs),
			fmt.Errorf("import phone number into retell: %w: %w", err, provisioning.ErrPending)
	}

	// Number is bought and imported: mark the pool row available for assignment.
	if _, err := p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: req.OrgID, Mode: req.Mode,
		From: storage.PhoneProvisioning, To: storage.PhoneAvailable, E164: e164,
	}); err != nil && !errors.Is(err, storage.ErrPhoneStateConflict) {
		// A conflict means a concurrent driver already advanced it — benign.
		return provisioning.Resource{}, fmt.Errorf("provision phone number: settle pool row: %w", err)
	}
	p.settleProfile(ctx, req.OrgID, req.Mode, pn.ID, supplierID, attrs)
	return p.resourceFrom(supplierID, e164, attrs), nil
}

// settleProfile gives a newly bought number its profile: where it rings, the
// name it shows as, and the default flag when it is the workspace's first. A
// failure here leaves a working number without its profile, which a person can
// set again; it never undoes the purchase.
func (p *Provisioner) settleProfile(ctx context.Context, orgID, mode, id, supplierID string, attrs provisionAttrs) {
	profile := storage.PhoneNumberProfile{
		DisplayNameStatus: storage.DisplayNameNone, InboundMode: storage.InboundAnswer,
		NumberType: attrs.NumberType, Locality: attrs.Locality, Region: attrs.Region,
	}
	if profile.NumberType == "" {
		profile.NumberType = "local"
	}
	if attrs.DisplayName != "" && profile.NumberType == "local" {
		profile.DisplayName, profile.DisplayNameStatus = attrs.DisplayName, storage.DisplayNamePending
		if err := p.supply.SetCallerName(ctx, supplierID, attrs.DisplayName); err != nil {
			slog.WarnContext(ctx, "phonebind: list caller name", "number", id, "err", err)
			profile.DisplayNameStatus = storage.DisplayNameFailed
		}
	}
	if _, err := p.store.UpdatePhoneNumberProfile(ctx, id, orgID, mode, profile); err != nil {
		slog.WarnContext(ctx, "phonebind: save number profile", "number", id, "err", err)
	}
	if _, err := p.store.GetDefaultPhoneNumber(ctx, orgID, mode); errors.Is(err, storage.ErrNotFound) {
		if _, err := p.store.SetDefaultPhoneNumber(ctx, id, orgID, mode); err != nil {
			slog.WarnContext(ctx, "phonebind: set default number", "number", id, "err", err)
		}
	}
}

// candidate returns the pool row and chosen E.164 for this resource, creating the
// row on first provision and adopting the persisted E.164 on a retry — so the
// number is fixed and durable before any money is spent.
func (p *Provisioner) candidate(ctx context.Context, req provisioning.ProvisionRequest, attrs provisionAttrs) (storage.PhoneNumber, string, error) {
	pn, err := p.store.GetPhoneNumberByResource(ctx, req.ResourceID)
	if err == nil && pn.E164 != "" {
		return pn, pn.E164, nil // adopt the persisted candidate
	}
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return storage.PhoneNumber{}, "", fmt.Errorf("provision phone number: %w", err)
	}

	// An explicit E.164 buys that exact number, one a search offered. One the
	// account already holds is refused rather than adopted: staging and
	// production share the supplier account, so adopting would let a workspace
	// take another deployment's number by its digits.
	e164 := attrs.E164
	if e164 != "" {
		owned, err := p.supply.FindOwnedByE164(ctx, e164)
		if err != nil {
			return storage.PhoneNumber{}, "", fmt.Errorf("provision phone number: look up %s: %w", e164, err)
		}
		if owned.ID != "" {
			return storage.PhoneNumber{}, "", ErrNumberTaken
		}
	}
	if e164 == "" {
		available, searchErr := p.supply.Search(ctx, attrs.Country, attrs.AreaCode)
		if searchErr != nil {
			return storage.PhoneNumber{}, "", fmt.Errorf("provision phone number: search telnyx: %w", searchErr)
		}
		if len(available) == 0 {
			return storage.PhoneNumber{}, "", fmt.Errorf("provision phone number: no numbers available for country %q area %q", attrs.Country, attrs.AreaCode)
		}
		e164 = available[0].PhoneNumber
	}

	// Persist the candidate BEFORE the purchase. If the row already exists (a retry
	// that had not yet stored an e164), reuse it; otherwise create it.
	if pn.ID == "" {
		pn, err = p.store.CreatePhoneNumber(ctx, storage.NewPhoneNumber{
			OrgID: req.OrgID, Mode: req.Mode, ResourceID: req.ResourceID,
			E164: e164, AssignmentStatus: storage.PhoneProvisioning,
		})
		if err != nil {
			return storage.PhoneNumber{}, "", fmt.Errorf("provision phone number: persist candidate: %w", err)
		}
	}
	return pn, e164, nil
}

// acquireNumber adopts an already-owned number or orders the exact E.164. An
// order still activating returns [telnyxsupply.ErrOrderPending], with the
// order id when Telnyx gave one, for the caller to park. When an order was
// already placed it only looks the number up, so a number still activating is
// never ordered twice; an order Telnyx failed, cancelled or deleted fails the
// provision rather than leave it waiting on a number that will never come.
func (p *Provisioner) acquireNumber(ctx context.Context, e164 string, parked parkedOrder) (telnyxsupply.PurchasedNumber, error) {
	owned, err := p.supply.FindOwnedByE164(ctx, e164)
	if err != nil {
		return telnyxsupply.PurchasedNumber{}, fmt.Errorf("look up owned number: %w", err)
	}
	if owned.ID != "" {
		return owned, nil
	}
	if parked.OrderPlaced {
		if parked.OrderID != "" {
			status, err := p.supply.OrderStatus(ctx, parked.OrderID)
			var httpErr *telnyxsupply.HTTPError
			switch {
			case errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound:
				return telnyxsupply.PurchasedNumber{}, fmt.Errorf("number order %s is gone: %w", parked.OrderID, ErrNumberTaken)
			case err == nil && orderEnded(status):
				return telnyxsupply.PurchasedNumber{}, fmt.Errorf("number order %s is %s: %w", parked.OrderID, status, ErrNumberTaken)
			}
			// Pending, a status this code doesn't know, or a failed read: it may
			// still land, so wait, up to orderWait.
		}
		if !parked.PlacedAt.IsZero() && p.clock.Now().Sub(parked.PlacedAt) > orderWait {
			return telnyxsupply.PurchasedNumber{}, fmt.Errorf("number order %s never landed: %w", parked.OrderID, ErrNumberTaken)
		}
		return telnyxsupply.PurchasedNumber{}, telnyxsupply.ErrOrderPending
	}
	purchased, err := p.supply.Purchase(ctx, e164)
	var httpErr *telnyxsupply.HTTPError
	if errors.As(err, &httpErr) && httpErr.Status >= 400 && httpErr.Status < 500 && httpErr.Status != http.StatusTooManyRequests {
		// A definitive refusal to sell: the number went to someone else.
		return telnyxsupply.PurchasedNumber{}, fmt.Errorf("purchase number: %w: %w", err, ErrNumberTaken)
	}
	if err != nil {
		return purchased, fmt.Errorf("purchase number: %w", err)
	}
	return purchased, nil
}

// orderEnded reports whether a Telnyx order status means it will never become a
// number.
func orderEnded(status string) bool {
	switch status {
	case telnyxsupply.OrderFailure, telnyxsupply.OrderCancelled, telnyxsupply.OrderDeleted:
		return true
	default:
		return false
	}
}

// Repair re-drives a parked provision: it re-imports the (already-bought) number
// into Retell, adopting it by E.164. A number parked while its order activated
// carries no supplier id yet, so the id is backfilled first — without it the
// number could never be released at Telnyx.
func (p *Provisioner) Repair(ctx context.Context, h provisioning.Handle) (provisioning.Resource, error) {
	var attrs storedAttrs
	_ = json.Unmarshal(h.Attributes, &attrs)
	if attrs.E164 == "" {
		return provisioning.Resource{}, fmt.Errorf("repair phone number: no e164 recorded")
	}
	if attrs.SupplierID == "" {
		owned, err := p.supply.FindOwnedByE164(ctx, attrs.E164)
		if err != nil {
			return provisioning.Resource{}, fmt.Errorf("repair phone number: %w: %w", err, provisioning.ErrPending)
		}
		if owned.ID == "" {
			return provisioning.Resource{},
				fmt.Errorf("repair phone number: %w: %w", telnyxsupply.ErrOrderPending, provisioning.ErrPending)
		}
		attrs.SupplierID = owned.ID
	}
	if _, err := p.provider.ImportNumber(ctx, phone.NumberImport{
		E164:              attrs.E164,
		TerminationURI:    p.cfg.SIPTerminationURI,
		SIPUsername:       p.cfg.SIPUsername,
		SIPPassword:       p.cfg.SIPPassword,
		InboundWebhookURL: p.inboundWebhookURL(),
		Nickname:          "shadway-" + h.OrgID,
	}); err != nil {
		// Persist a freshly backfilled supplier id even while the import is still
		// pending, so the release path never loses track of the bought number.
		return p.repairResource(h, attrs),
			fmt.Errorf("repair phone number: %w: %w", err, provisioning.ErrPending)
	}
	if pn, err := p.store.GetPhoneNumberByResource(ctx, h.ResourceID); err == nil {
		_, _ = p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
			ID: pn.ID, OrgID: h.OrgID, Mode: h.Mode,
			From: storage.PhoneProvisioning, To: storage.PhoneAvailable, E164: attrs.E164,
		})
	}
	return p.repairResource(h, attrs), nil
}

// repairResource projects a repair's refreshed attributes (and, when it changed,
// the supplier id) for the service to merge; the service keeps the row's sealed
// identity when ExternalRef is empty.
func (p *Provisioner) repairResource(h provisioning.Handle, attrs storedAttrs) provisioning.Resource {
	stored, _ := json.Marshal(attrs)
	res := provisioning.Resource{Attributes: stored}
	if attrs.SupplierID != "" && attrs.SupplierID != h.ExternalRef {
		res.ExternalRef = attrs.SupplierID
	}
	return res
}

// Suspend is record-only: there is nothing to disable at the vendor beyond the
// entitlement gate, which already blocks execution.
func (p *Provisioner) Suspend(_ context.Context, _ provisioning.Handle) error { return nil }

// Release removes the number from Retell and deletes it at Telnyx, then marks
// the pool row released. Both vendor calls are idempotent (a 404 is success).
func (p *Provisioner) Release(ctx context.Context, h provisioning.Handle) error {
	var attrs storedAttrs
	_ = json.Unmarshal(h.Attributes, &attrs)
	if attrs.E164 != "" {
		if err := p.provider.RemoveNumber(ctx, attrs.E164); err != nil {
			return fmt.Errorf("release phone number: remove from retell: %w", err)
		}
	}
	if h.ExternalRef != "" {
		if err := p.supply.Release(ctx, h.ExternalRef); err != nil {
			return fmt.Errorf("release phone number: release at telnyx: %w", err)
		}
	}
	if pn, err := p.store.GetPhoneNumberByResource(ctx, h.ResourceID); err == nil && pn.AssignmentStatus != storage.PhoneReleased {
		_, _ = p.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
			ID: pn.ID, OrgID: h.OrgID, Mode: h.Mode, From: pn.AssignmentStatus, To: storage.PhoneReleased,
		})
	}
	return nil
}

// resourceFrom projects the provisioned number into the provisioning.Resource the
// service seals: the Telnyx phone-number id as the external ref, the sealed
// calling identity, and the operator-visible attributes.
func (p *Provisioner) resourceFrom(supplierID, e164 string, attrs provisionAttrs) provisioning.Resource {
	creds, _ := json.Marshal(credentials{Ref: phone.PackNumber(phone.Number{E164: e164})})
	stored, _ := json.Marshal(storedAttrs{
		E164: e164, Country: attrs.Country, AreaCode: attrs.AreaCode, SupplierID: supplierID,
	})
	return provisioning.Resource{ExternalRef: supplierID, Credentials: creds, Attributes: stored}
}

// inboundWebhookURL is where Retell should send the synchronous inbound-call
// decision for numbers this deployment imports.
func (p *Provisioner) inboundWebhookURL() string {
	if p.cfg.PublicBaseURL == "" {
		return ""
	}
	return p.cfg.PublicBaseURL + "/ingress/phone/inbound"
}

// unmarshalAttrs decodes request attributes, tolerating an empty payload.
func unmarshalAttrs(raw []byte, into any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("phonebind: parse resource attributes: %w", err)
	}
	return nil
}

// The concrete client stays importable for the composition root's constructor
// while the provisioner works against numberSupply.
var _ numberSupply = (*telnyxsupply.Client)(nil)
