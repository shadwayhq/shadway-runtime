package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Public add-on statuses. "suspended" is an operator or billing hold that an
// organization cannot lift itself; "off" covers never granted and ended.
const (
	AddonOn        = "on"
	AddonOff       = "off"
	AddonSuspended = "suspended"
)

// Setup steps an add-on that is on but not yet usable is waiting on.
const (
	AddonSetupConnectMailbox      = "connect_mailbox"
	AddonSetupAddPhoneNumber      = "add_phone_number"
	AddonSetupChooseSendingNumber = "choose_sending_number"
)

// selfServePlan labels entitlements an organization granted itself, so an
// operator reading the entitlements table can tell them from sold plans.
const selfServePlan = "self_serve"

// smsSenderResourceType matches smsbind.ResourceType without importing the
// vendor binding into the service layer.
const smsSenderResourceType = "sms_sender"

var (
	// ErrAddonUnknown means the path names no add-on in the catalog.
	ErrAddonUnknown = errors.New("service: unknown add-on")
	// ErrAddonNotSelfServe means this deployment keeps the add-on
	// operator-granted.
	ErrAddonNotSelfServe = errors.New("service: add-on is not self-serve")
	// ErrAddonUnavailable means the deployment has no provider for the add-on.
	ErrAddonUnavailable = errors.New("service: add-on provider is not configured")
	// ErrAddonSuspended means an operator or billing hold blocks the add-on.
	ErrAddonSuspended = errors.New("service: add-on is suspended")
	// ErrAddonNotEnabled means the operation needs the add-on turned on first.
	ErrAddonNotEnabled = errors.New("service: add-on is not enabled")
	// ErrPhoneNumberNotUsable means the number is released or not yet
	// provisioned, so nothing can send from it.
	ErrPhoneNumberNotUsable = errors.New("service: phone number is not usable")
)

// usablePhoneStatuses are the pool states whose number exists at the carrier
// and can place calls or send texts.
var usablePhoneStatuses = []string{
	storage.PhoneAvailable, storage.PhoneAssigning, storage.PhoneAssigned, storage.PhoneDraining,
}

// AddonState is one add-on as an organization sees it: whether it is on,
// whether it can be turned on here, and what setup remains before tasks can
// use it.
type AddonState struct {
	Name      string
	Status    string
	Available bool
	SelfServe bool
	// Ready is true when the add-on is on and holds everything it needs to
	// run. Setup names the missing step when it is on but not ready.
	Ready bool
	Setup string
	// SendingNumber is the E.164 texts are sent from (sms only).
	SendingNumber string
}

// AddonStore is the persistence the add-on endpoints read.
type AddonStore interface {
	GetEntitlement(ctx context.Context, orgID, mode, addon string) (storage.Entitlement, error)
	ListManagedResources(ctx context.Context, orgID, mode string, f storage.ManagedResourceFilter, limit int32, afterCreated *time.Time, afterID *string) ([]storage.ManagedResource, error)
	GetPhoneNumber(ctx context.Context, id, orgID, mode string) (storage.PhoneNumber, error)
	ListPhoneNumbers(ctx context.Context, orgID, mode string, statuses []string, limit int32, afterCreated *time.Time, afterID *string) ([]storage.PhoneNumber, error)
}

// AddonProvisioner is the slice of the provisioning service the add-on
// endpoints drive.
type AddonProvisioner interface {
	Provision(ctx context.Context, orgID, mode string, spec provisioning.ProvisionSpec) (storage.ManagedResource, error)
	Repair(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error)
	Release(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error)
}

// AddonsDeps are the service's collaborators. Grant and End are the
// entitlements service's lifecycle calls; they are functions so this package
// does not construct that service or depend on its resource outcomes.
type AddonsDeps struct {
	Store       AddonStore
	Provisioner AddonProvisioner
	Grant       func(ctx context.Context, orgID, mode, addon, plan string) error
	End         func(ctx context.Context, orgID, mode, addon string) error
	SyncCatalog func(ctx context.Context, orgID, mode string) error
	// Available reports whether this deployment has a provider for an add-on.
	Available func(addon string) bool
	// SelfServe are the add-ons an organization admin may toggle.
	SelfServe []string
}

// Addons is the use-case layer behind /v1/addons: it reports each add-on's
// state and lets an organization admin turn self-serve add-ons on and off and
// pick the number texts are sent from.
type Addons struct {
	store       AddonStore
	provisioner AddonProvisioner
	grant       func(ctx context.Context, orgID, mode, addon, plan string) error
	end         func(ctx context.Context, orgID, mode, addon string) error
	syncCatalog func(ctx context.Context, orgID, mode string) error
	available   func(addon string) bool
	selfServe   map[string]bool
}

// NewAddons builds the service.
func NewAddons(d AddonsDeps) *Addons {
	selfServe := make(map[string]bool, len(d.SelfServe))
	for _, name := range d.SelfServe {
		selfServe[name] = true
	}
	return &Addons{
		store: d.Store, provisioner: d.Provisioner, grant: d.Grant, end: d.End,
		syncCatalog: d.SyncCatalog, available: d.Available, selfServe: selfServe,
	}
}

// List returns every catalog add-on, sorted by name.
func (s *Addons) List(ctx context.Context, orgID, mode string) ([]AddonState, error) {
	names := make([]string, 0, len(entitlements.Addons))
	for name := range entitlements.Addons {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]AddonState, 0, len(names))
	for _, name := range names {
		st, err := s.Get(ctx, orgID, mode, name)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// Get returns one add-on's state.
func (s *Addons) Get(ctx context.Context, orgID, mode, name string) (AddonState, error) {
	if _, ok := entitlements.Addons[name]; !ok {
		return AddonState{}, ErrAddonUnknown
	}
	st := AddonState{Name: name, Status: AddonOff, Available: s.available(name), SelfServe: s.selfServe[name]}
	ent, err := s.store.GetEntitlement(ctx, orgID, mode, name)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return st, nil
	case err != nil:
		return AddonState{}, fmt.Errorf("get entitlement %s: %w", name, err)
	}
	switch ent.Status {
	case storage.EntitlementActive:
		st.Status = AddonOn
	case storage.EntitlementSuspended:
		st.Status = AddonSuspended
		return st, nil
	default:
		return st, nil
	}
	if err := s.readiness(ctx, orgID, mode, &st); err != nil {
		return AddonState{}, err
	}
	return st, nil
}

// Enable turns an add-on on. Re-enabling an ended add-on also repairs the
// resources that ending it suspended, so a phone number or mailbox comes back
// rather than sitting idle. It never lifts a suspension: that hold belongs to
// an operator or to billing.
func (s *Addons) Enable(ctx context.Context, orgID, mode, name string) (AddonState, error) {
	if err := s.checkToggle(name); err != nil {
		return AddonState{}, err
	}
	if !s.available(name) {
		return AddonState{}, ErrAddonUnavailable
	}
	current, err := s.Get(ctx, orgID, mode, name)
	if err != nil {
		return AddonState{}, err
	}
	switch current.Status {
	case AddonSuspended:
		return AddonState{}, ErrAddonSuspended
	case AddonOn:
		return current, nil
	}
	if err := s.grant(ctx, orgID, mode, name, selfServePlan); err != nil {
		return AddonState{}, fmt.Errorf("grant %s: %w", name, err)
	}
	if err := s.repairSuspended(ctx, orgID, mode, name); err != nil {
		return AddonState{}, err
	}
	// Granting is what makes the add-on's actions exist in the org's catalog;
	// without the sync the add-on reads as on but no task can use it.
	if err := s.syncCatalog(ctx, orgID, mode); err != nil {
		return AddonState{}, fmt.Errorf("sync catalog: %w", err)
	}
	return s.Get(ctx, orgID, mode, name)
}

// Disable turns an add-on off. Its resources are suspended, not released, so
// turning it back on keeps the same numbers and mailboxes.
func (s *Addons) Disable(ctx context.Context, orgID, mode, name string) (AddonState, error) {
	if err := s.checkToggle(name); err != nil {
		return AddonState{}, err
	}
	current, err := s.Get(ctx, orgID, mode, name)
	if err != nil {
		return AddonState{}, err
	}
	if current.Status == AddonOff {
		return current, nil
	}
	if err := s.end(ctx, orgID, mode, name); err != nil {
		return AddonState{}, fmt.Errorf("end %s: %w", name, err)
	}
	return s.Get(ctx, orgID, mode, name)
}

// SetSendingNumber binds texts to one of the organization's phone numbers. A
// sender is routing state keyed by its number, so choosing a number again
// reuses its sender, and every other sender is released so exactly one stays
// active for tasks to pin.
func (s *Addons) SetSendingNumber(ctx context.Context, orgID, mode, phoneID string) (AddonState, error) {
	current, err := s.Get(ctx, orgID, mode, "sms")
	if err != nil {
		return AddonState{}, err
	}
	if current.Status != AddonOn {
		return AddonState{}, ErrAddonNotEnabled
	}
	pn, err := s.store.GetPhoneNumber(ctx, phoneID, orgID, mode)
	if err != nil {
		return AddonState{}, err
	}
	if pn.E164 == "" || !slices.Contains(usablePhoneStatuses, pn.AssignmentStatus) {
		return AddonState{}, ErrPhoneNumberNotUsable
	}
	attrs, err := json.Marshal(struct {
		From string `json:"from"`
	}{From: pn.E164})
	if err != nil {
		return AddonState{}, err
	}
	sender, err := s.provisioner.Provision(ctx, orgID, mode, provisioning.ProvisionSpec{
		ResourceType: smsSenderResourceType, IdempotencyKey: "sms_sender:" + pn.E164, Attributes: attrs,
	})
	if err != nil {
		return AddonState{}, fmt.Errorf("provision sms sender: %w", err)
	}
	if sender.Status == storage.ResourceSuspended || sender.Status == storage.ResourceFailed {
		if sender, err = s.provisioner.Repair(ctx, sender.ID, orgID, mode); err != nil {
			return AddonState{}, fmt.Errorf("repair sms sender: %w", err)
		}
	}
	others, err := s.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{
		ResourceTypes: []string{smsSenderResourceType},
		Statuses:      []string{storage.ResourceActive, storage.ResourceSuspended, storage.ResourceFailed},
	}, 100, nil, nil)
	if err != nil {
		return AddonState{}, fmt.Errorf("list sms senders: %w", err)
	}
	for _, row := range others {
		if row.ID == sender.ID {
			continue
		}
		if _, err := s.provisioner.Release(ctx, row.ID, orgID, mode); err != nil {
			return AddonState{}, fmt.Errorf("release sms sender %s: %w", row.ID, err)
		}
	}
	return s.Get(ctx, orgID, mode, "sms")
}

func (s *Addons) checkToggle(name string) error {
	if _, ok := entitlements.Addons[name]; !ok {
		return ErrAddonUnknown
	}
	if !s.selfServe[name] {
		return ErrAddonNotSelfServe
	}
	return nil
}

// readiness fills Ready and Setup for an add-on that is on.
func (s *Addons) readiness(ctx context.Context, orgID, mode string, st *AddonState) error {
	switch st.Name {
	case "mailbox":
		n, err := s.countActive(ctx, orgID, mode, "email_inbox")
		if err != nil {
			return err
		}
		st.Ready, st.Setup = n > 0, setupUnless(n > 0, AddonSetupConnectMailbox)
	case "email":
		n, err := s.countActive(ctx, orgID, mode, "email_sender")
		if err != nil {
			return err
		}
		st.Ready = n > 0
	case "phone":
		numbers, err := s.store.ListPhoneNumbers(ctx, orgID, mode, usablePhoneStatuses, 1, nil, nil)
		if err != nil {
			return fmt.Errorf("list phone numbers: %w", err)
		}
		st.Ready, st.Setup = len(numbers) > 0, setupUnless(len(numbers) > 0, AddonSetupAddPhoneNumber)
	case "sms":
		from, err := s.sendingNumber(ctx, orgID, mode)
		if err != nil {
			return err
		}
		st.SendingNumber = from
		st.Ready, st.Setup = from != "", setupUnless(from != "", AddonSetupChooseSendingNumber)
	default:
		// Runtime-ephemeral add-ons (browser, research) hold no resource.
		st.Ready = true
	}
	return nil
}

func (s *Addons) countActive(ctx context.Context, orgID, mode, resourceType string) (int, error) {
	rows, err := s.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{
		ResourceTypes: []string{resourceType}, Statuses: []string{storage.ResourceActive},
	}, 1, nil, nil)
	if err != nil {
		return 0, fmt.Errorf("list %s: %w", resourceType, err)
	}
	return len(rows), nil
}

// sendingNumber reads the active sender's from number; an unbound sender (the
// one granting provisions) has none.
func (s *Addons) sendingNumber(ctx context.Context, orgID, mode string) (string, error) {
	rows, err := s.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{
		ResourceTypes: []string{smsSenderResourceType}, Statuses: []string{storage.ResourceActive},
	}, 10, nil, nil)
	if err != nil {
		return "", fmt.Errorf("list sms senders: %w", err)
	}
	for _, row := range rows {
		var attrs struct {
			From string `json:"from"`
		}
		if len(row.Attributes) > 0 && json.Unmarshal(row.Attributes, &attrs) == nil && attrs.From != "" {
			return attrs.From, nil
		}
	}
	return "", nil
}

// repairSuspended brings back the resources an earlier End suspended.
// Granting only re-drives a singleton's own keyed resource, so numbers,
// mailboxes and chosen senders need this.
func (s *Addons) repairSuspended(ctx context.Context, orgID, mode, name string) error {
	types := entitlements.Addons[name].ResourceTypes
	if len(types) == 0 {
		return nil
	}
	rows, err := s.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{
		ResourceTypes: types, Statuses: []string{storage.ResourceSuspended},
	}, 100, nil, nil)
	if err != nil {
		return fmt.Errorf("list suspended %s resources: %w", name, err)
	}
	for _, row := range rows {
		if _, err := s.provisioner.Repair(ctx, row.ID, orgID, mode); err != nil {
			return fmt.Errorf("repair %s: %w", row.ID, err)
		}
	}
	return nil
}

func setupUnless(ready bool, step string) string {
	if ready {
		return ""
	}
	return step
}
