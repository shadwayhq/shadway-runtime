package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Safety defaults for a capability registered without them. The contract makes
// risk, effect, verify, and idempotency optional; a control plane must still
// pick a value, and the conservative one is "assume it changes something and do
// not repeat it on our own." A registrant who knows better states it explicitly.
const (
	defaultRisk        = "none"
	defaultEffect      = "write"
	defaultVerify      = "none"
	defaultIdempotency = "none"
)

// Capabilities is the use-cases behind the capability endpoints. It owns the two
// derivations the storage layer should not: the safety defaults above and the
// schema hash that lets a breaking change be detected.
type Capabilities struct {
	store *storage.Store
}

// NewCapabilities builds the capability use-cases over a store.
func NewCapabilities(store *storage.Store) *Capabilities { return &Capabilities{store: store} }

// NewCapability is a request to register a capability. The schemas and authorize
// blob arrive as canonical JSON (map-marshaled, so key order is stable). The
// four safety fields may be empty; the service fills its defaults.
type NewCapability struct {
	Name         string
	Description  string
	Risk         string
	Effect       string
	InputSchema  []byte
	OutputSchema []byte
	Authorize    []byte
	Verify       string
	Idempotency  string
	Metadata     map[string]string
}

// CreateCapability registers a capability for the caller's organization and
// mode, filling safety defaults and computing the schema hash.
func (s *Capabilities) CreateCapability(ctx context.Context, orgID, mode string, n NewCapability) (storage.Capability, error) {
	meta, err := marshalMetadata(n.Metadata)
	if err != nil {
		return storage.Capability{}, err
	}
	authorize := n.Authorize
	if authorize == nil {
		authorize = []byte("{}")
	}
	return s.store.CreateCapability(ctx, storage.NewCapability{
		OrgID: orgID, Mode: mode, Name: n.Name, Description: n.Description,
		Risk:        orDefault(n.Risk, defaultRisk),
		Effect:      orDefault(n.Effect, defaultEffect),
		InputSchema: n.InputSchema, OutputSchema: n.OutputSchema, Authorize: authorize,
		Verify:      orDefault(n.Verify, defaultVerify),
		Idempotency: orDefault(n.Idempotency, defaultIdempotency),
		SchemaHash:  schemaHash(n.InputSchema, n.OutputSchema),
		Metadata:    meta,
	})
}

// Capability reads one capability within the caller's organization and mode.
func (s *Capabilities) Capability(ctx context.Context, orgID, mode, id string) (storage.Capability, error) {
	return s.store.GetCapability(ctx, id, orgID, mode)
}

// CapabilityUpdate is the set of capability fields a caller may change. A nil
// field is left untouched. Changing the description cuts a new revision; only
// status or metadata does not — that rule is enforced in storage.
type CapabilityUpdate struct {
	Description *string
	Status      *string
	Metadata    map[string]string
}

// UpdateCapability applies a partial update and returns the updated capability.
func (s *Capabilities) UpdateCapability(ctx context.Context, orgID, mode, id string, u CapabilityUpdate) (storage.Capability, error) {
	patch := storage.CapabilityPatch{Description: u.Description, Status: u.Status}
	if u.Metadata != nil {
		raw, err := marshalMetadata(u.Metadata)
		if err != nil {
			return storage.Capability{}, err
		}
		patch.Metadata = raw
	}
	return s.store.UpdateCapability(ctx, id, orgID, mode, patch)
}

// CapabilityPage is one page of capabilities plus whether more follow and the
// resume cursor.
type CapabilityPage struct {
	Capabilities []storage.Capability
	HasMore      bool
	NextCursor   string
}

// ListCapabilities returns a page of capabilities newest first.
func (s *Capabilities) ListCapabilities(ctx context.Context, orgID, mode string, limit int, after string) (CapabilityPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return CapabilityPage{}, err
	}
	rows, err := s.store.ListCapabilities(ctx, orgID, mode, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return CapabilityPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(c storage.Capability) (time.Time, string) {
		return c.CreatedAt, c.ID
	})
	return CapabilityPage{Capabilities: page, HasMore: hasMore, NextCursor: next}, nil
}

// schemaHash is the SHA-256 of the input and output schemas, hex-encoded — the
// fingerprint that makes a breaking schema change detectable (and, by contract,
// a reason to require a new capability rather than a new revision). The schemas
// are already canonical JSON, so equal schemas hash equally; a length-prefixed
// separator keeps the two from blurring into one at the join.
func schemaHash(input, output []byte) string {
	h := sha256.New()
	h.Write(input)
	h.Write([]byte{0}) // a byte no JSON value can contain, so the boundary is unambiguous
	h.Write(output)
	return hex.EncodeToString(h.Sum(nil))
}

// orDefault returns v, or the fallback when v is empty.
func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
