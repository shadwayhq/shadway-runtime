// Package modelconnections owns write-only customer inference credentials.
package modelconnections

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

var (
	ErrPermission  = errors.New("model connections: authorized human required")
	ErrCredential  = errors.New("model connections: credential unavailable")
	ErrEntitlement = errors.New("model connections: customer keys are not permitted by the plan")
	ErrInput       = errors.New("model connections: unsupported vendor or invalid credential")
)

type Store interface {
	GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error)
	ModelConnection(context.Context, string, string) (storage.ModelConnection, error)
	PutModelConnection(context.Context, string, string, []byte, []byte, string) (sqlcgen.PutModelConnectionRow, error)
	RevokeModelConnection(context.Context, string, string, string) error
	ListModelConnections(context.Context, string) ([]sqlcgen.ListModelConnectionsRow, error)
	MarkModelConnectionUsed(ctx context.Context, orgID, id string, version int64, at time.Time) error
	MarkModelConnectionFailed(ctx context.Context, orgID, id string, version int64, at time.Time, message string) error
}

// Key health writes happen on the model call's path, so they are bounded well
// below any call's own latency and never extend a canceled call.
const (
	healthWriteTimeout = 2 * time.Second
	usedWriteInterval  = time.Minute
)

type Actor struct {
	OrgID     string
	UserID    string
	CanManage bool
}

// Factory accepts a vendor and secret only. No caller-controlled endpoint exists.
type Factory func(vendor, key string) (modeldriver.Driver, error)

type Service struct {
	store          Store
	cipher         *secrets.Cipher
	fingerprintKey []byte
	factory        Factory
	log            *slog.Logger
	now            func() time.Time

	// usedMu guards lastUsed, the in-process half of the last_used_at throttle:
	// connection id to when this instance last wrote it. It grows with the
	// number of connections, not calls.
	usedMu   sync.Mutex
	lastUsed map[string]time.Time
}

func New(store Store, key []byte, factory Factory) (*Service, error) {
	if store == nil || factory == nil {
		return nil, errors.New("model connections: store and driver factory required")
	}
	cipher, err := secrets.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return &Service{
		store: store, cipher: cipher, fingerprintKey: append([]byte(nil), key...), factory: factory,
		log: slog.Default(), now: time.Now, lastUsed: make(map[string]time.Time),
	}, nil
}

// UseLogger sets where failed key-health writes are reported. Call it before
// the service handles model calls.
func (s *Service) UseLogger(log *slog.Logger) {
	if log != nil {
		s.log = log
	}
}

func (s *Service) Put(ctx context.Context, actor Actor, vendor, credential, key string) (sqlcgen.PutModelConnectionRow, error) {
	var zero sqlcgen.PutModelConnectionRow
	if !authorized(actor) {
		return zero, ErrPermission
	}
	if !supported(vendor) || len(credential) < 8 || len(credential) > 8192 || strings.TrimSpace(credential) != credential || strings.ContainsAny(credential, "\r\n") {
		return zero, ErrInput
	}
	if err := s.checkEntitlement(ctx, actor.OrgID); err != nil {
		return zero, err
	}
	encrypted, err := s.cipher.SealFor(purpose(actor.OrgID, vendor), []byte(credential))
	if err != nil {
		return zero, err
	}
	mac := hmac.New(sha256.New, s.fingerprintKey)
	_, _ = mac.Write([]byte(purpose(actor.OrgID, vendor)))
	_, _ = mac.Write([]byte(credential))
	return s.store.PutModelConnection(ctx, actor.OrgID, vendor, encrypted, mac.Sum(nil), key)
}

func (s *Service) Revoke(ctx context.Context, actor Actor, id, key string) error {
	if !authorized(actor) {
		return ErrPermission
	}
	return s.store.RevokeModelConnection(ctx, actor.OrgID, id, key)
}

func (s *Service) List(ctx context.Context, actor Actor) ([]sqlcgen.ListModelConnectionsRow, error) {
	if !authorized(actor) {
		return nil, ErrPermission
	}
	return s.store.ListModelConnections(ctx, actor.OrgID)
}

// Select performs an uncached tenant lookup before every call. A revoked record,
// database outage or decryption failure blocks the call instead of changing who
// pays. Platform-internal calls intentionally have no customer credentials.
func (s *Service) Select(ctx context.Context, vendor string) (modeldriver.Driver, error) {
	if admission.IsInternalCall(ctx) {
		return nil, nil
	}
	identity, ok := admission.IdentityFrom(ctx)
	if !ok || identity.OrgID == "" {
		return nil, ErrCredential
	}
	connection, err := s.store.ModelConnection(ctx, identity.OrgID, vendor)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrCredential
	}
	if connection.Status != "active" {
		return nil, ErrCredential
	}
	if err := s.checkEntitlement(ctx, identity.OrgID); err != nil {
		return nil, ErrCredential
	}
	plaintext, err := s.cipher.OpenFor(purpose(identity.OrgID, vendor), connection.EncryptedKey)
	if err != nil {
		return nil, ErrCredential
	}
	driver, err := s.factory(vendor, string(plaintext))
	clear(plaintext)
	if err != nil || driver == nil {
		return nil, ErrCredential
	}
	return healthDriver{inner: driver, service: s, orgID: identity.OrgID, vendor: vendor, id: connection.ID, version: connection.Version}, nil
}

// healthDriver records how a customer key is doing for the Models page. It
// never changes the call's outcome: a failed health write is logged and the
// completion or error is returned as the vendor gave it.
type healthDriver struct {
	inner   modeldriver.Driver
	service *Service
	orgID   string
	vendor  string
	id      string
	version int64
}

func (d healthDriver) Plan(ctx context.Context, request modeldriver.Request) (modeldriver.Completion, error) {
	completion, err := d.inner.Plan(ctx, request)
	switch {
	case err == nil:
		d.service.recordUsed(ctx, d)
	case modeldriver.ClassOf(err) == modeldriver.ClassAuth:
		d.service.recordFailed(ctx, d)
	}
	return completion, err
}

// recordUsed writes last_used_at at most once a minute per connection per
// instance. The query repeats the check so a fleet also writes about once a
// minute. The timestamp is claimed before the write, so concurrent calls do
// not all write, and a failed write waits a minute rather than retrying hot.
func (s *Service) recordUsed(ctx context.Context, d healthDriver) {
	now := s.now()
	s.usedMu.Lock()
	last, ok := s.lastUsed[d.id]
	fresh := ok && now.Sub(last) < usedWriteInterval
	if !fresh {
		s.lastUsed[d.id] = now
	}
	s.usedMu.Unlock()
	if fresh {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthWriteTimeout)
	defer cancel()
	if err := s.store.MarkModelConnectionUsed(ctx, d.orgID, d.id, d.version, now); err != nil {
		s.log.Warn("model connection: record use", "connection", d.id, "error", err)
	}
}

// recordFailed is not throttled: an auth failure stops the task that hit it,
// so these writes are as rare as the failures.
func (s *Service) recordFailed(ctx context.Context, d healthDriver) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthWriteTimeout)
	defer cancel()
	if err := s.store.MarkModelConnectionFailed(ctx, d.orgID, d.id, d.version, s.now(), vendorName(d.vendor)+" rejected the key."); err != nil {
		s.log.Warn("model connection: record failure", "connection", d.id, "error", err)
	}
}

func vendorName(vendor string) string {
	switch vendor {
	case "anthropic":
		return "Anthropic"
	case "openrouter":
		return "OpenRouter"
	case "dashscope":
		return "DashScope"
	}
	return vendor
}

func supported(vendor string) bool {
	return vendor == "anthropic" || vendor == "openrouter" || vendor == "dashscope"
}
func authorized(actor Actor) bool { return actor.OrgID != "" && actor.UserID != "" && actor.CanManage }
func purpose(org, vendor string) string {
	// Encoding prevents ambiguous tenant/vendor concatenations.
	raw, _ := json.Marshal([]string{"model-connection", org, vendor})
	return string(raw)
}

func (s *Service) Rotate(ctx context.Context, actor Actor, id, credential, key string) (sqlcgen.PutModelConnectionRow, error) {
	rows, err := s.List(ctx, actor)
	if err != nil {
		return sqlcgen.PutModelConnectionRow{}, err
	}
	for _, row := range rows {
		if row.ID == id {
			return s.Put(ctx, actor, row.Vendor, credential, key)
		}
	}
	return sqlcgen.PutModelConnectionRow{}, storage.ErrNotFound
}

// Revocation and listing remain available even when a plan disables BYOK.
func (s *Service) checkEntitlement(ctx context.Context, orgID string) error {
	plan, err := s.store.GetPlanEntitlement(ctx, orgID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return ErrCredential
	}
	if !plan.Limits.BYOK {
		return ErrEntitlement
	}
	return nil
}
