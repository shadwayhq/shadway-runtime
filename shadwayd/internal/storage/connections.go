package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Connection is a business-app connection's metadata. It never carries
// credentials; ConnectionSecret does, for the executing path only.
type Connection struct {
	ID                  string
	OrgID               string
	Mode                string
	ConnectorID         string
	Status              string
	AuthKind            string
	DisplayName         string
	AccountLabel        string
	Settings            map[string]string
	GrantedScopes       []string
	CredentialExpiresAt *time.Time
	Brokered            bool
	CreatedBy           string
	CreatedAt           time.Time
	UpdatedAt           time.Time
	LastUsedAt          *time.Time
	LastTestedAt        *time.Time
	LastErrorAt         *time.Time
	LastError           string
}

// ConnectionSecret is a connection's sealed credentials and the facts needed
// to open and refresh them.
type ConnectionSecret struct {
	ID                   string
	OrgID                string
	Mode                 string
	ConnectorID          string
	Status               string
	AuthKind             string
	Settings             map[string]string
	EncryptedCredentials []byte
	Version              int64
	ExpiresAt            *time.Time
	BrokerAccountID      string
}

// NewConnection is a pending connection to insert.
type NewConnection struct {
	OrgID       string
	Mode        string
	ConnectorID string
	AuthKind    string
	DisplayName string
	Settings    map[string]string
	CreatedBy   string
}

// ActivateConnection is the first set of credentials for a connection.
type ActivateConnection struct {
	OrgID, Mode, ID      string
	EncryptedCredentials []byte
	BrokerAccountID      string
	ExpiresAt            *time.Time
	GrantedScopes        []string
	AccountLabel         string
	Settings             map[string]string
}

// ConnectionOAuthState is a pending authorization.
type ConnectionOAuthState struct {
	NonceHash         []byte
	ConnectionID      string
	OrgID             string
	Mode              string
	Step              string
	EncryptedVerifier []byte
	ReturnURL         string
	ExpiresAt         time.Time
}

// ErrStaleCredentials reports that a concurrent refresh already replaced the
// credentials the caller read.
var ErrStaleCredentials = errors.New("storage: connection credentials changed concurrently")

// InsertConnection creates a pending connection.
func (s *Store) InsertConnection(ctx context.Context, c NewConnection) (Connection, error) {
	settings, err := marshalSettings(c.Settings)
	if err != nil {
		return Connection{}, err
	}
	row, err := s.q.InsertConnection(ctx, sqlcgen.InsertConnectionParams{
		ID: ids.New("con"), OrgID: c.OrgID, Mode: c.Mode, ConnectorID: c.ConnectorID, AuthKind: c.AuthKind,
		DisplayName: c.DisplayName, Settings: settings, CreatedBy: strPtr(c.CreatedBy),
	})
	if err != nil {
		return Connection{}, err
	}
	return connectionFrom(sqlcgen.GetConnectionRow(row)), nil
}

// Connection reads one connection's metadata.
func (s *Store) Connection(ctx context.Context, orgID, mode, id string) (Connection, error) {
	row, err := s.q.GetConnection(ctx, sqlcgen.GetConnectionParams{OrgID: orgID, Mode: mode, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return Connection{}, ErrNotFound
	}
	if err != nil {
		return Connection{}, err
	}
	return connectionFrom(row), nil
}

// ListConnections pages a workspace's connections, oldest first. connectorID
// empty lists every app.
func (s *Store) ListConnections(ctx context.Context, orgID, mode, connectorID string, afterCreated *time.Time, afterID string, limit int32) ([]Connection, error) {
	rows, err := s.q.ListConnections(ctx, sqlcgen.ListConnectionsParams{
		OrgID: orgID, Mode: mode, ConnectorID: strPtr(connectorID), AfterCreated: afterCreated, AfterID: strPtr(afterID), PageLimit: limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Connection, 0, len(rows))
	for _, r := range rows {
		out = append(out, connectionFrom(sqlcgen.GetConnectionRow(r)))
	}
	return out, nil
}

// ConnectionSecret reads a connection's sealed credentials.
func (s *Store) ConnectionSecret(ctx context.Context, orgID, mode, id string) (ConnectionSecret, error) {
	row, err := s.q.GetConnectionSecret(ctx, sqlcgen.GetConnectionSecretParams{OrgID: orgID, Mode: mode, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return ConnectionSecret{}, ErrNotFound
	}
	if err != nil {
		return ConnectionSecret{}, err
	}
	return ConnectionSecret{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, ConnectorID: row.ConnectorID, Status: row.Status, AuthKind: row.AuthKind,
		Settings: unmarshalSettings(row.Settings), EncryptedCredentials: row.EncryptedCredentials, Version: row.CredentialVersion,
		ExpiresAt: row.CredentialExpiresAt, BrokerAccountID: deref(row.BrokerAccountID),
	}, nil
}

// ActivateConnection stores a pending connection's first credentials.
func (s *Store) ActivateConnection(ctx context.Context, a ActivateConnection) error {
	settings, err := marshalSettings(a.Settings)
	if err != nil {
		return err
	}
	scopes := a.GrantedScopes
	if scopes == nil {
		scopes = []string{}
	}
	// Connecting an app resumes the operations paused waiting on it, in the
	// same write, so none is left paused once the app works.
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		n, err := q.ActivateConnection(ctx, sqlcgen.ActivateConnectionParams{
			EncryptedCredentials: a.EncryptedCredentials, BrokerAccountID: strPtr(a.BrokerAccountID), ExpiresAt: a.ExpiresAt,
			GrantedScopes: scopes, AccountLabel: strPtr(a.AccountLabel), Settings: settings, OrgID: a.OrgID, Mode: a.Mode, ID: a.ID,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		c, err := q.GetConnection(ctx, sqlcgen.GetConnectionParams{OrgID: a.OrgID, Mode: a.Mode, ID: a.ID})
		if err != nil {
			return fmt.Errorf("storage: read activated connection %s: %w", a.ID, err)
		}
		return resumeAppWaiters(ctx, q, a.OrgID, a.Mode, c.ConnectorID)
	})
}

// RotateConnectionCredentials replaces credentials read at version.
func (s *Store) RotateConnectionCredentials(ctx context.Context, orgID, mode, id string, version int64, encrypted []byte, expiresAt *time.Time) error {
	n, err := s.q.RotateConnectionCredentials(ctx, sqlcgen.RotateConnectionCredentialsParams{
		EncryptedCredentials: encrypted, ExpiresAt: expiresAt, OrgID: orgID, Mode: mode, ID: id, Version: version,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrStaleCredentials
	}
	return nil
}

// MarkConnectionUsed records use at most about once a minute.
func (s *Store) MarkConnectionUsed(ctx context.Context, id string, at time.Time) error {
	return s.q.MarkConnectionUsed(ctx, sqlcgen.MarkConnectionUsedParams{ID: id, UsedAt: at})
}

// MarkConnectionFailed flags a connection whose credential was refused.
func (s *Store) MarkConnectionFailed(ctx context.Context, id string, at time.Time, message string) error {
	return s.q.MarkConnectionFailed(ctx, sqlcgen.MarkConnectionFailedParams{ID: id, FailedAt: at, Message: message})
}

// MarkConnectionTested records a connection test; an empty message is a pass.
func (s *Store) MarkConnectionTested(ctx context.Context, orgID, mode, id string, at time.Time, message string) error {
	return s.q.MarkConnectionTested(ctx, sqlcgen.MarkConnectionTestedParams{OrgID: orgID, Mode: mode, ID: id, TestedAt: at, Message: strPtr(message)})
}

// RevokeConnection deletes a connection's credentials and marks it revoked.
func (s *Store) RevokeConnection(ctx context.Context, orgID, mode, id string) error {
	_, err := s.q.RevokeConnection(ctx, sqlcgen.RevokeConnectionParams{OrgID: orgID, Mode: mode, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// InsertConnectionOAuthState records a pending authorization.
func (s *Store) InsertConnectionOAuthState(ctx context.Context, st ConnectionOAuthState) error {
	return s.q.InsertConnectionOAuthState(ctx, sqlcgen.InsertConnectionOAuthStateParams{
		NonceHash: st.NonceHash, ConnectionID: st.ConnectionID, OrgID: st.OrgID, Mode: st.Mode, Step: st.Step,
		EncryptedVerifier: st.EncryptedVerifier, ReturnUrl: strPtr(st.ReturnURL), ExpiresAt: st.ExpiresAt,
	})
}

// ConsumeConnectionOAuthState claims a pending authorization once.
func (s *Store) ConsumeConnectionOAuthState(ctx context.Context, nonceHash []byte) (ConnectionOAuthState, error) {
	row, err := s.q.ConsumeConnectionOAuthState(ctx, nonceHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConnectionOAuthState{}, ErrNotFound
	}
	if err != nil {
		return ConnectionOAuthState{}, err
	}
	return ConnectionOAuthState{
		NonceHash: nonceHash, ConnectionID: row.ConnectionID, OrgID: row.OrgID, Mode: row.Mode, Step: row.Step,
		EncryptedVerifier: row.EncryptedVerifier, ReturnURL: deref(row.ReturnUrl),
	}, nil
}

// DeleteExpiredConnectionOAuthStates prunes old authorizations.
func (s *Store) DeleteExpiredConnectionOAuthStates(ctx context.Context) (int64, error) {
	return s.q.DeleteExpiredConnectionOAuthStates(ctx)
}

// ConnectorRequest is one person's request for a coming-soon app.
type ConnectorRequest struct {
	ID          string
	OrgID       string
	ConnectorID string
	RequestedBy string
	IntendedUse string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// UpsertConnectorRequest records (or updates) a request for an app.
func (s *Store) UpsertConnectorRequest(ctx context.Context, orgID, connectorID, requestedBy, intendedUse string) (ConnectorRequest, error) {
	row, err := s.q.UpsertConnectorRequest(ctx, sqlcgen.UpsertConnectorRequestParams{
		ID: ids.New("cnr"), OrgID: orgID, ConnectorID: connectorID, RequestedBy: requestedBy, IntendedUse: intendedUse,
	})
	if err != nil {
		return ConnectorRequest{}, err
	}
	return ConnectorRequest{ID: row.ID, OrgID: row.OrgID, ConnectorID: row.ConnectorID, RequestedBy: row.RequestedBy,
		IntendedUse: row.IntendedUse, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}, nil
}

// ConnectorRequestCounts returns how many people in a workspace asked for
// each app.
func (s *Store) ConnectorRequestCounts(ctx context.Context, orgID string) (map[string]int64, error) {
	rows, err := s.q.CountConnectorRequests(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.ConnectorID] = r.Requests
	}
	return out, nil
}

// ConnectorEffect is a claimed connector write.
type ConnectorEffect struct {
	Fingerprint  []byte
	State        string
	Output       json.RawMessage
	ErrorCode    string
	ErrorMessage string
}

// ClaimConnectorEffect claims (connection, key) for one write attempt. fresh
// reports that the caller owns the attempt; otherwise the existing record is
// returned.
func (s *Store) ClaimConnectorEffect(ctx context.Context, connectionID, key string, fingerprint []byte) (ConnectorEffect, bool, error) {
	params := sqlcgen.ClaimConnectorEffectParams{ConnectionID: connectionID, IdempotencyKey: key, Fingerprint: fingerprint}
	row, err := s.q.ClaimConnectorEffect(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		// A concurrent claim committed after this statement's snapshot; a
		// second statement sees it.
		row, err = s.q.ClaimConnectorEffect(ctx, params)
	}
	if err != nil {
		return ConnectorEffect{}, false, err
	}
	return ConnectorEffect{
		Fingerprint: row.Fingerprint, State: row.State, Output: row.Output,
		ErrorCode: deref(row.ErrorCode), ErrorMessage: deref(row.ErrorMessage),
	}, row.Inserted, nil
}

// CompleteConnectorEffect records the outcome of an owned attempt.
func (s *Store) CompleteConnectorEffect(ctx context.Context, connectionID, key string, e ConnectorEffect) error {
	return s.q.CompleteConnectorEffect(ctx, sqlcgen.CompleteConnectorEffectParams{
		ConnectionID: connectionID, IdempotencyKey: key, State: e.State, Output: e.Output,
		ErrorCode: strPtr(e.ErrorCode), ErrorMessage: strPtr(e.ErrorMessage),
	})
}

func connectionFrom(r sqlcgen.GetConnectionRow) Connection {
	return Connection{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, ConnectorID: r.ConnectorID, Status: r.Status, AuthKind: r.AuthKind,
		DisplayName: r.DisplayName, AccountLabel: deref(r.AccountLabel), Settings: unmarshalSettings(r.Settings),
		GrantedScopes: r.GrantedScopes, CredentialExpiresAt: r.CredentialExpiresAt, Brokered: r.Brokered,
		CreatedBy: deref(r.CreatedBy), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, LastUsedAt: r.LastUsedAt,
		LastTestedAt: r.LastTestedAt, LastErrorAt: r.LastErrorAt, LastError: deref(r.LastError),
	}
}

func marshalSettings(settings map[string]string) ([]byte, error) {
	if settings == nil {
		return []byte(`{}`), nil
	}
	return json.Marshal(settings)
}

func unmarshalSettings(raw []byte) map[string]string {
	out := map[string]string{}
	if len(raw) == 0 {
		return out
	}
	var loose map[string]any
	if err := json.Unmarshal(raw, &loose); err != nil {
		return out
	}
	for k, v := range loose {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// ConnectorWatch is a trigger a connection is watching.
type ConnectorWatch struct {
	ID                    string
	ConnectionID          string
	OrgID                 string
	Mode                  string
	ConnectorID           string
	TriggerKey            string
	Params                map[string]string
	ParamsKey             string
	HookID                string
	Cursor                *string
	VendorSubscriptionID  string
	VendorResourceID      string
	VendorResource        string
	SubscriptionExpiresAt *time.Time
	NextPollAt            time.Time
}

// UpsertConnectorWatch starts (or resumes) watching a trigger with params.
func (s *Store) UpsertConnectorWatch(ctx context.Context, connectionID, trigger string, params map[string]string, paramsKey string) (ConnectorWatch, error) {
	raw, err := marshalSettings(params)
	if err != nil {
		return ConnectorWatch{}, err
	}
	row, err := s.q.UpsertConnectorWatch(ctx, sqlcgen.UpsertConnectorWatchParams{
		ID: ids.New("cnw"), ConnectionID: connectionID, TriggerKey: trigger, Params: raw, ParamsKey: paramsKey, HookID: ids.New("hook"),
	})
	if err != nil {
		return ConnectorWatch{}, err
	}
	return watchFrom(row, "", "", ""), nil
}

// ConnectorWatchByHook finds an active watch by its delivery path segment.
func (s *Store) ConnectorWatchByHook(ctx context.Context, hookID string) (ConnectorWatch, error) {
	row, err := s.q.GetConnectorWatchByHook(ctx, hookID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConnectorWatch{}, ErrNotFound
	}
	if err != nil {
		return ConnectorWatch{}, err
	}
	return watchFrom(sqlcgen.ConnectorWatch{
		ID: row.ID, ConnectionID: row.ConnectionID, TriggerKey: row.TriggerKey, Params: row.Params, ParamsKey: row.ParamsKey, HookID: row.HookID, Cursor: row.Cursor,
		VendorSubscriptionID: row.VendorSubscriptionID, VendorResourceID: row.VendorResourceID, VendorResource: row.VendorResource,
		SubscriptionExpiresAt: row.SubscriptionExpiresAt, NextPollAt: row.NextPollAt,
	}, row.OrgID, row.Mode, row.ConnectorID), nil
}

// DeleteConnectorWatch stops watching a trigger and returns what was watched.
func (s *Store) DeleteConnectorWatch(ctx context.Context, connectionID, trigger, paramsKey string) (ConnectorWatch, error) {
	row, err := s.q.DeleteConnectorWatch(ctx, sqlcgen.DeleteConnectorWatchParams{ConnectionID: connectionID, TriggerKey: trigger, ParamsKey: paramsKey})
	if errors.Is(err, pgx.ErrNoRows) {
		return ConnectorWatch{}, ErrNotFound
	}
	if err != nil {
		return ConnectorWatch{}, err
	}
	return watchFrom(row, "", "", ""), nil
}

// DueConnectorWatches lists watches whose next poll is due.
func (s *Store) DueConnectorWatches(ctx context.Context, now time.Time, limit int32) ([]ConnectorWatch, error) {
	rows, err := s.q.ListDueConnectorWatches(ctx, sqlcgen.ListDueConnectorWatchesParams{Now: now, PageLimit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]ConnectorWatch, 0, len(rows))
	for _, r := range rows {
		out = append(out, watchFrom(sqlcgen.ConnectorWatch{
			ID: r.ID, ConnectionID: r.ConnectionID, TriggerKey: r.TriggerKey, Params: r.Params, ParamsKey: r.ParamsKey, HookID: r.HookID, Cursor: r.Cursor,
			VendorSubscriptionID: r.VendorSubscriptionID, VendorResourceID: r.VendorResourceID, VendorResource: r.VendorResource,
			SubscriptionExpiresAt: r.SubscriptionExpiresAt, NextPollAt: r.NextPollAt,
		}, r.OrgID, r.Mode, r.ConnectorID))
	}
	return out, nil
}

// RenewableConnectorWatches lists subscriptions expiring before the bound.
func (s *Store) RenewableConnectorWatches(ctx context.Context, before time.Time, limit int32) ([]ConnectorWatch, error) {
	rows, err := s.q.ListRenewableConnectorWatches(ctx, sqlcgen.ListRenewableConnectorWatchesParams{Before: before, PageLimit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]ConnectorWatch, 0, len(rows))
	for _, r := range rows {
		out = append(out, watchFrom(sqlcgen.ConnectorWatch{
			ID: r.ID, ConnectionID: r.ConnectionID, TriggerKey: r.TriggerKey, Params: r.Params, ParamsKey: r.ParamsKey, HookID: r.HookID, Cursor: r.Cursor,
			VendorSubscriptionID: r.VendorSubscriptionID, VendorResourceID: r.VendorResourceID, VendorResource: r.VendorResource,
			SubscriptionExpiresAt: r.SubscriptionExpiresAt, NextPollAt: r.NextPollAt,
		}, r.OrgID, r.Mode, r.ConnectorID))
	}
	return out, nil
}

// ErrCursorMoved reports that another poller advanced the watch first.
var ErrCursorMoved = errors.New("storage: connector watch cursor moved concurrently")

// AdvanceConnectorWatch moves a watch's cursor from old to next.
func (s *Store) AdvanceConnectorWatch(ctx context.Context, id string, old, next *string, polledAt, nextPoll time.Time, lastError string) error {
	n, err := s.q.AdvanceConnectorWatch(ctx, sqlcgen.AdvanceConnectorWatchParams{
		ID: id, OldCursor: old, NewCursor: next, PolledAt: polledAt, NextPollAt: nextPoll, LastError: strPtr(lastError),
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrCursorMoved
	}
	return nil
}

// SetConnectorWatchSubscription records (or clears) the vendor subscription.
func (s *Store) SetConnectorWatchSubscription(ctx context.Context, id, vendorID, resourceID, resource string, expiresAt *time.Time) error {
	return s.q.SetConnectorWatchSubscription(ctx, sqlcgen.SetConnectorWatchSubscriptionParams{
		ID: id, VendorSubscriptionID: strPtr(vendorID), VendorResourceID: strPtr(resourceID), VendorResource: strPtr(resource), ExpiresAt: expiresAt,
	})
}

// NudgeConnectorWatch makes a watch's next poll due at at (now).
func (s *Store) NudgeConnectorWatch(ctx context.Context, id string, at time.Time) error {
	return s.q.NudgeConnectorWatch(ctx, sqlcgen.NudgeConnectorWatchParams{ID: id, At: at})
}

// ConnectorEvent is one observed change.
type ConnectorEvent struct {
	WatchID, ConnectionID, OrgID, Mode, TriggerKey, EventKey, ItemID string
	Payload                                                          json.RawMessage
}

// InsertConnectorEvent records a change once per (watch, event key). It
// reports whether the change was new.
func (s *Store) InsertConnectorEvent(ctx context.Context, e ConnectorEvent) (bool, error) {
	payload := e.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	n, err := s.q.InsertConnectorEvent(ctx, sqlcgen.InsertConnectorEventParams{
		ID: ids.New("cev"), WatchID: e.WatchID, ConnectionID: e.ConnectionID, OrgID: e.OrgID, Mode: e.Mode,
		TriggerKey: e.TriggerKey, EventKey: e.EventKey, ItemID: e.ItemID, Payload: payload,
	})
	return n > 0, err
}

func watchFrom(r sqlcgen.ConnectorWatch, orgID, mode, connectorID string) ConnectorWatch {
	return ConnectorWatch{
		ID: r.ID, ConnectionID: r.ConnectionID, OrgID: orgID, Mode: mode, ConnectorID: connectorID, TriggerKey: r.TriggerKey,
		Params: unmarshalSettings(r.Params), ParamsKey: r.ParamsKey, HookID: r.HookID, Cursor: r.Cursor, VendorSubscriptionID: deref(r.VendorSubscriptionID),
		VendorResourceID: deref(r.VendorResourceID), VendorResource: deref(r.VendorResource),
		SubscriptionExpiresAt: r.SubscriptionExpiresAt, NextPollAt: r.NextPollAt,
	}
}
