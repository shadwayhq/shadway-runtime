// Package sourcecatalog owns the organization's evidence source instances:
// the built-in public web and upload sources every organization has, and
// the instances that connections add. It is the control-plane side of
// sourcing; the retrieval gateway and retriever read what it records.
package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Options say which built-in sources have a working adapter behind them.
type Options struct {
	// PublicWebAvailable is true when a web search vendor is configured. The
	// public web instance is always recorded so mandates can name it, and it
	// is requires_action until the vendor is configured.
	PublicWebAvailable bool
}

// Catalog is the source instance use-cases.
type Catalog struct {
	store *storage.Store
	clock shadway.Clock
	opts  Options
}

// New builds a catalog.
func New(store *storage.Store, clock shadway.Clock, opts Options) *Catalog {
	return &Catalog{store: store, clock: clock, opts: opts}
}

// Errors the catalog returns.
var (
	// ErrUnknownSource: the name resolves to no instance of the organization.
	ErrUnknownSource = errors.New("sourcecatalog: unknown source")
	// ErrRequiresAction: an operator tried to enable a source whose
	// connection must be repaired first.
	ErrRequiresAction = errors.New("sourcecatalog: source requires action before it can be enabled")
)

// PublicWebDescriptor is what the public web source declares. It can yield
// authoritative pages (a regulator's site, an institution's policy page)
// but never the principal's own signed documents or account records.
func PublicWebDescriptor() source.Descriptor {
	return source.Descriptor{
		Kind:        source.KindPublicWeb,
		Domains:     []source.InformationDomain{source.DomainPublic, source.DomainRegulation, source.DomainPolicy},
		ObjectKinds: []artifact.Kind{artifact.KindWebPage},
		Modes:       source.Modes{Search: true, Lookup: true},
		Freshness:   source.FreshnessIndexed,
		PossibleSourceClasses: []epistemic.SourceClass{
			epistemic.SourceGeneralWeb, epistemic.SourceSecondary,
			epistemic.SourceGovernmentAuthority, epistemic.SourceInstitutionPolicy,
		},
		AuthenticityFloor: epistemic.AuthenticityUnverified,
	}
}

// HumanDescriptor is what the upload source declares. Uploads are whatever
// the person supplied, so every class is possible and none is verified.
func HumanDescriptor() source.Descriptor {
	return source.Descriptor{
		Kind: source.KindHuman,
		Domains: []source.InformationDomain{
			source.DomainAgreements, source.DomainCorrespondence, source.DomainAccounts, source.DomainInternal,
		},
		ObjectKinds:       []artifact.Kind{artifact.KindDocument, artifact.KindImage, artifact.KindOther},
		Modes:             source.Modes{Search: true},
		Freshness:         source.FreshnessStatic,
		AuthenticityFloor: epistemic.AuthenticityUserSuppliedUnverified,
	}
}

// GmailDescriptor is what a connected Gmail mailbox declares. Messages are
// correspondence; attachments can be signed agreements, account statements,
// or anything else a person mails.
func GmailDescriptor() source.Descriptor {
	return source.Descriptor{
		Kind:        source.KindGmail,
		Domains:     []source.InformationDomain{source.DomainCorrespondence, source.DomainAgreements, source.DomainAccounts},
		ObjectKinds: []artifact.Kind{artifact.KindEmailMessage, artifact.KindEmailAttachment},
		Modes:       source.Modes{Search: true},
		Freshness:   source.FreshnessLive,
		PossibleSourceClasses: []epistemic.SourceClass{
			epistemic.SourceCorrespondence, epistemic.SourceSignedAgreement,
			epistemic.SourceAccountRecord, epistemic.SourceUserProvidedDocument,
		},
		AuthenticityFloor: epistemic.AuthenticityUnverified,
	}
}

// EnsureBuiltins records the organization's public web and upload sources
// in one mode if they are missing, and moves the public web source between
// active and requires_action to match whether a vendor is configured. An
// operator's disabled stays disabled.
func (c *Catalog) EnsureBuiltins(ctx context.Context, orgID, mode string) error {
	now := c.clock.Now()
	webStatus := source.StatusRequiresAction
	if c.opts.PublicWebAvailable {
		webStatus = source.StatusActive
	}
	builtins := []storage.SourceInstance{
		{Mode: mode, Instance: source.Instance{
			ID: source.PublicWebInstanceID(orgID, mode), OrgID: orgID, Kind: source.KindPublicWeb,
			Status: webStatus, Descriptor: PublicWebDescriptor(), DisplayName: "Public web", CreatedAt: now,
		}},
		{Mode: mode, Instance: source.Instance{
			ID: source.HumanInstanceID(orgID, mode), OrgID: orgID, Kind: source.KindHuman,
			Status: source.StatusActive, Descriptor: HumanDescriptor(), DisplayName: "Uploads", CreatedAt: now,
		}},
	}
	for _, b := range builtins {
		if err := c.store.InsertSourceInstance(ctx, b); err != nil {
			return err
		}
	}

	web, err := c.store.GetSourceInstance(ctx, source.PublicWebInstanceID(orgID, mode), orgID, mode)
	if err != nil {
		return err
	}
	switch {
	case web.Instance.Status == source.StatusRequiresAction && c.opts.PublicWebAvailable:
		web.Instance.Status = source.StatusActive
	case web.Instance.Status == source.StatusActive && !c.opts.PublicWebAvailable:
		web.Instance.Status = source.StatusRequiresAction
	default:
		return nil
	}
	web.UpdatedAt = now
	_, err = c.store.UpdateSourceInstance(ctx, web)
	return err
}

// EnsureConnection records or refreshes the instance one connection exposes.
// It is called when a managed resource becomes active; a repaired connection
// returns its instance to active. displayName is shown to operators and in
// the planner's catalog listing.
func (c *Catalog) EnsureConnection(ctx context.Context, orgID, mode string, kind source.Kind, connectionID, displayName string) (storage.SourceInstance, error) {
	desc, ok := descriptorFor(kind)
	if !ok {
		return storage.SourceInstance{}, fmt.Errorf("sourcecatalog: no descriptor for source kind %q", kind)
	}
	now := c.clock.Now()
	existing, err := c.store.FindSourceInstanceByConnection(ctx, orgID, mode, kind, connectionID)
	if err == nil {
		existing.Instance.Status = source.StatusActive
		existing.Instance.Descriptor = desc
		existing.Instance.LastVerifiedAt = now
		existing.UpdatedAt = now
		if displayName != "" {
			existing.Instance.DisplayName = displayName
		}
		return c.store.UpdateSourceInstance(ctx, existing)
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return storage.SourceInstance{}, err
	}
	si := storage.SourceInstance{Mode: mode, Instance: source.Instance{
		ID: ids.New("src"), OrgID: orgID, Kind: kind, ConnectionID: connectionID, Status: source.StatusActive,
		Descriptor: desc, DisplayName: displayName, CreatedAt: now, LastVerifiedAt: now,
	}}
	if err := c.store.InsertSourceInstance(ctx, si); err != nil {
		return storage.SourceInstance{}, err
	}
	return c.store.FindSourceInstanceByConnection(ctx, orgID, mode, kind, connectionID)
}

// MarkRequiresAction flags a connection's instance as needing repair.
func (c *Catalog) MarkRequiresAction(ctx context.Context, orgID, mode string, kind source.Kind, connectionID string) error {
	si, err := c.store.FindSourceInstanceByConnection(ctx, orgID, mode, kind, connectionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if si.Instance.Status == source.StatusDisabled {
		return nil
	}
	si.Instance.Status = source.StatusRequiresAction
	si.UpdatedAt = c.clock.Now()
	_, err = c.store.UpdateSourceInstance(ctx, si)
	return err
}

// List returns the organization's instances in one mode, built-ins ensured,
// oldest first.
func (c *Catalog) List(ctx context.Context, orgID, mode string) ([]storage.SourceInstance, error) {
	if err := c.EnsureBuiltins(ctx, orgID, mode); err != nil {
		return nil, err
	}
	return c.store.ListSourceInstances(ctx, orgID, mode)
}

// Get reads one instance.
func (c *Catalog) Get(ctx context.Context, orgID, mode, id string) (storage.SourceInstance, error) {
	if err := c.EnsureBuiltins(ctx, orgID, mode); err != nil {
		return storage.SourceInstance{}, err
	}
	return c.store.GetSourceInstance(ctx, id, orgID, mode)
}

// Update is what an operator may change.
type Update struct {
	// Status is active or disabled; empty leaves it unchanged.
	Status source.Status
	// Scope replaces the ceiling when non-nil.
	Scope *source.Scope
}

// Update applies an operator change. Enabling a source that requires action
// is refused: the connection must be repaired, which re-activates it.
func (c *Catalog) Update(ctx context.Context, orgID, mode, id string, u Update) (storage.SourceInstance, error) {
	si, err := c.Get(ctx, orgID, mode, id)
	if err != nil {
		return storage.SourceInstance{}, err
	}
	switch u.Status {
	case "":
	case source.StatusActive:
		if si.Instance.Status == source.StatusRequiresAction {
			return storage.SourceInstance{}, ErrRequiresAction
		}
		si.Instance.Status = source.StatusActive
	case source.StatusDisabled:
		si.Instance.Status = source.StatusDisabled
	default:
		return storage.SourceInstance{}, fmt.Errorf("sourcecatalog: status %q cannot be set by an operator", u.Status)
	}
	if u.Scope != nil {
		si.Instance.Scope = *u.Scope
	}
	si.UpdatedAt = c.clock.Now()
	return c.store.UpdateSourceInstance(ctx, si)
}

// Resolve maps a name in a mandate authority to an instance. A name is an
// instance id or a kind; a kind resolves only when the organization has
// exactly one instance of it in the mode.
func (c *Catalog) Resolve(ctx context.Context, orgID, mode, name string) (storage.SourceInstance, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return storage.SourceInstance{}, ErrUnknownSource
	}
	all, err := c.List(ctx, orgID, mode)
	if err != nil {
		return storage.SourceInstance{}, err
	}
	var byKind []storage.SourceInstance
	for _, si := range all {
		if si.Instance.ID == name {
			return si, nil
		}
		if string(si.Instance.Kind) == name {
			byKind = append(byKind, si)
		}
	}
	switch len(byKind) {
	case 1:
		return byKind[0], nil
	case 0:
		return storage.SourceInstance{}, ErrUnknownSource
	default:
		return storage.SourceInstance{}, fmt.Errorf("%w: %q names %d sources; use an id", ErrUnknownSource, name, len(byKind))
	}
}

func descriptorFor(kind source.Kind) (source.Descriptor, bool) {
	switch kind {
	case source.KindGmail:
		return GmailDescriptor(), true
	case source.KindPublicWeb:
		return PublicWebDescriptor(), true
	case source.KindHuman:
		return HumanDescriptor(), true
	}
	return source.Descriptor{}, false
}
