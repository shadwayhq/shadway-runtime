package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// mailboxResourceType is the managed resource a connected mailbox is. It
// matches mailboxbind.ResourceType; importing that package would pull the
// vendor client into the service layer.
const mailboxResourceType = "email_inbox"

// defaultMailboxRefreshInterval bounds how often a read re-checks one pending
// mailbox with the vendor. UI polling every second or two must not turn into
// one vendor call per poll per open tab.
const defaultMailboxRefreshInterval = 5 * time.Second

// Public mailbox statuses.
const (
	MailboxPending        = "pending"
	MailboxActive         = "active"
	MailboxRequiresAction = "requires_action"
	MailboxReleased       = "released"
)

var (
	// ErrMailboxNotEntitled means the organization lacks an active mailbox
	// add-on.
	ErrMailboxNotEntitled = errors.New("service: mailbox add-on is not enabled")
	// ErrMailboxProviderUnavailable means the requested mail service is not
	// configured on this deployment.
	ErrMailboxProviderUnavailable = errors.New("service: mailbox provider is not configured")
	// ErrMailboxReturnURL means return_url is malformed or its origin is not
	// on the deployment allowlist.
	ErrMailboxReturnURL = errors.New("service: mailbox return URL is not allowed")
)

// MailboxProvisioner is the slice of the provisioning service the mailbox
// endpoints drive.
type MailboxProvisioner interface {
	Provision(ctx context.Context, orgID, mode string, spec provisioning.ProvisionSpec) (storage.ManagedResource, error)
	Repair(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error)
	Release(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error)
	OpenCredentials(ctx context.Context, id, orgID, mode string) ([]byte, error)
}

// MailboxStore is the persistence the mailbox endpoints read.
type MailboxStore interface {
	GetManagedResource(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error)
	ListManagedResources(ctx context.Context, orgID, mode string, f storage.ManagedResourceFilter, limit int32, afterCreated *time.Time, afterID *string) ([]storage.ManagedResource, error)
	FindSourceInstanceByConnection(ctx context.Context, orgID, mode string, kind source.Kind, connectionID string) (storage.SourceInstance, error)
	GetEntitlement(ctx context.Context, orgID, mode, addon string) (storage.Entitlement, error)
}

// MailboxResourcesConfig configures the mailbox endpoints.
type MailboxResourcesConfig struct {
	// Providers are the mail services this deployment can connect, the
	// toolkits with a configured auth config.
	Providers []string
	// ReturnOrigins are the exact origins (scheme://host[:port]) a return_url
	// may point at. Empty rejects every return_url.
	ReturnOrigins []string
	// RefreshInterval overrides defaultMailboxRefreshInterval.
	RefreshInterval time.Duration
}

// MailboxResourcesDeps are the service's collaborators.
type MailboxResourcesDeps struct {
	Store       MailboxStore
	Provisioner MailboxProvisioner
	// SyncCatalog installs the managed mailbox capabilities for a tenant. It
	// is idempotent; nil skips it.
	SyncCatalog func(ctx context.Context, orgID, mode string) error
	Clock       shadway.Clock
	Config      MailboxResourcesConfig
}

// MailboxResource is one connected (or connecting) mailbox as the public API
// shows it.
type MailboxResource struct {
	ID         string
	Provider   string
	Status     string
	Address    string
	ConnectURL string
	SourceID   string
	// ConnectedBy is the person who connected it; empty for mailboxes
	// connected before it was recorded.
	ConnectedBy string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// MailboxResourcePage is one page of mailboxes plus the cursor to resume
// after.
type MailboxResourcePage struct {
	Mailboxes  []MailboxResource
	HasMore    bool
	NextCursor string
}

// MailboxResources is the use-case layer behind /v1/resources/mailbox. It
// drives the same provisioning state machine as the operator CLI, keyed by the
// organization as the vendor-side user so every connection of one workspace
// is owned by one stable identity.
type MailboxResources struct {
	store       MailboxStore
	provisioner MailboxProvisioner
	syncCatalog func(ctx context.Context, orgID, mode string) error
	clock       shadway.Clock
	providers   []string
	origins     []string
	interval    time.Duration

	mu sync.Mutex
	// checked is when each pending mailbox was last re-checked inline.
	checked map[string]time.Time
}

// NewMailboxResources builds the service.
func NewMailboxResources(d MailboxResourcesDeps) *MailboxResources {
	interval := d.Config.RefreshInterval
	if interval <= 0 {
		interval = defaultMailboxRefreshInterval
	}
	return &MailboxResources{
		store: d.Store, provisioner: d.Provisioner, syncCatalog: d.SyncCatalog, clock: d.Clock,
		providers: slices.Clone(d.Config.Providers), origins: slices.Clone(d.Config.ReturnOrigins),
		interval: interval, checked: make(map[string]time.Time),
	}
}

// Create starts connecting a mailbox. key scopes the provisioning request, so
// a retried create returns the same mailbox instead of opening a second
// consent link.
func (s *MailboxResources) Create(ctx context.Context, orgID, mode, connectedBy, key, provider, returnURL string) (MailboxResource, error) {
	ent, err := s.store.GetEntitlement(ctx, orgID, mode, "mailbox")
	if errors.Is(err, storage.ErrNotFound) || (err == nil && ent.Status != storage.EntitlementActive) {
		return MailboxResource{}, ErrMailboxNotEntitled
	}
	if err != nil {
		return MailboxResource{}, err
	}
	if !slices.Contains(s.providers, provider) {
		return MailboxResource{}, ErrMailboxProviderUnavailable
	}
	if returnURL != "" && !s.returnAllowed(returnURL) {
		return MailboxResource{}, ErrMailboxReturnURL
	}
	// A tenant granted the add-on outside admission may not have the mailbox
	// capabilities installed yet; a connected mailbox is useless without them.
	if s.syncCatalog != nil {
		if err := s.syncCatalog(ctx, orgID, mode); err != nil {
			return MailboxResource{}, fmt.Errorf("sync mailbox catalog: %w", err)
		}
	}
	attrs, err := json.Marshal(struct {
		Toolkit     string `json:"toolkit"`
		User        string `json:"user"`
		CallbackURL string `json:"callback_url,omitempty"`
		ConnectedBy string `json:"connected_by,omitempty"`
	}{Toolkit: provider, User: orgID, CallbackURL: returnURL, ConnectedBy: connectedBy})
	if err != nil {
		return MailboxResource{}, err
	}
	row, err := s.provisioner.Provision(ctx, orgID, mode, provisioning.ProvisionSpec{
		ResourceType: mailboxResourceType, IdempotencyKey: "api:mailbox:" + key, Attributes: attrs,
	})
	if err != nil {
		return MailboxResource{}, err
	}
	return s.view(ctx, row)
}

// Get reads one mailbox. A pending mailbox is re-checked with the vendor at
// most once per refresh interval, so a polling UI sees consent land without
// waiting for the reconciler's slower cadence.
func (s *MailboxResources) Get(ctx context.Context, orgID, mode, id string) (MailboxResource, error) {
	row, err := s.get(ctx, orgID, mode, id)
	if err != nil {
		return MailboxResource{}, err
	}
	if row.Status == storage.ResourceProvisioning && s.dueForCheck(row.ID) {
		// A failed check is not the caller's problem: the stored row is still
		// accurate, and the reconciler keeps polling on its own schedule.
		if repaired, err := s.provisioner.Repair(ctx, row.ID, orgID, mode); err == nil {
			row = repaired
		} else if fresh, err := s.get(ctx, orgID, mode, id); err == nil {
			row = fresh
		}
	}
	return s.view(ctx, row)
}

// List returns a page of the tenant's mailboxes, newest first.
func (s *MailboxResources) List(ctx context.Context, orgID, mode string, limit int, after string) (MailboxResourcePage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return MailboxResourcePage{}, err
	}
	rows, err := s.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{ResourceTypes: []string{mailboxResourceType}}, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return MailboxResourcePage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(r storage.ManagedResource) (time.Time, string) {
		return r.CreatedAt, r.ID
	})
	out := make([]MailboxResource, 0, len(page))
	for _, row := range page {
		v, err := s.view(ctx, row)
		if err != nil {
			return MailboxResourcePage{}, err
		}
		out = append(out, v)
	}
	return MailboxResourcePage{Mailboxes: out, HasMore: hasMore, NextCursor: next}, nil
}

// Release disconnects a mailbox. Releasing a released mailbox returns it
// unchanged.
func (s *MailboxResources) Release(ctx context.Context, orgID, mode, id string) (MailboxResource, error) {
	if _, err := s.get(ctx, orgID, mode, id); err != nil {
		return MailboxResource{}, err
	}
	row, err := s.provisioner.Release(ctx, id, orgID, mode)
	if err != nil {
		return MailboxResource{}, err
	}
	return s.view(ctx, row)
}

// get reads a managed resource and hides every other resource type behind
// ErrNotFound, so a mailbox id cannot be used to probe phone or email rows.
func (s *MailboxResources) get(ctx context.Context, orgID, mode, id string) (storage.ManagedResource, error) {
	row, err := s.store.GetManagedResource(ctx, id, orgID, mode)
	if err != nil {
		return storage.ManagedResource{}, err
	}
	if row.ResourceType != mailboxResourceType {
		return storage.ManagedResource{}, storage.ErrNotFound
	}
	return row, nil
}

func (s *MailboxResources) dueForCheck(id string) bool {
	now := s.clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.checked[id]; ok && now.Sub(last) < s.interval {
		return false
	}
	// Bound memory: entries older than the interval no longer throttle
	// anything, so they can go whenever the map grows.
	if len(s.checked) >= 1024 {
		for k, t := range s.checked {
			if now.Sub(t) >= s.interval {
				delete(s.checked, k)
			}
		}
	}
	s.checked[id] = now
	return true
}

// returnAllowed accepts an absolute http(s) URL whose origin is allowlisted
// exactly. Matching origins rather than prefixes keeps
// https://app.example.com.evil.test from passing as https://app.example.com.
func (s *MailboxResources) returnAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	return slices.Contains(s.origins, strings.ToLower(u.Scheme+"://"+u.Host))
}

func (s *MailboxResources) view(ctx context.Context, row storage.ManagedResource) (MailboxResource, error) {
	var attrs struct {
		Toolkit          string `json:"toolkit"`
		ConnectionStatus string `json:"connection_status"`
		Address          string `json:"address"`
		ConnectedBy      string `json:"connected_by"`
	}
	// Attributes are provider-owned JSON; a decode failure only blanks the
	// descriptive fields.
	_ = json.Unmarshal(row.Attributes, &attrs)
	v := MailboxResource{
		ID: row.ID, Provider: attrs.Toolkit, Status: mailboxStatus(row.Status, attrs.ConnectionStatus),
		ConnectedBy: attrs.ConnectedBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	switch v.Status {
	case MailboxActive:
		v.Address = attrs.Address
		si, err := s.store.FindSourceInstanceByConnection(ctx, row.OrgID, row.Mode, source.KindGmail, row.ID)
		switch {
		case err == nil:
			v.SourceID = si.Instance.ID
		case !errors.Is(err, storage.ErrNotFound):
			return MailboxResource{}, err
		}
	case MailboxPending:
		creds, err := s.provisioner.OpenCredentials(ctx, row.ID, row.OrgID, row.Mode)
		if err != nil {
			return MailboxResource{}, err
		}
		var pending struct {
			ConnectURL string `json:"connect_url"`
		}
		if len(creds) > 0 && json.Unmarshal(creds, &pending) == nil {
			v.ConnectURL = pending.ConnectURL
		}
	}
	return v, nil
}

// mailboxStatus collapses the resource state machine and the vendor
// connection state onto the public lifecycle.
func mailboxStatus(resourceStatus, connectionStatus string) string {
	switch resourceStatus {
	case storage.ResourceActive:
		return MailboxActive
	case storage.ResourceProvisioning:
		if connectionStatus == "failed" || connectionStatus == "expired" {
			return MailboxRequiresAction
		}
		return MailboxPending
	case storage.ResourceReleasing, storage.ResourceReleased:
		return MailboxReleased
	default:
		// failed or suspended: the owner or an operator has to act.
		return MailboxRequiresAction
	}
}
