package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// IdempotencyRecord is a stored idempotency key: the request that first took it
// and, once the handler finished, the response to replay.
type IdempotencyRecord struct {
	OrgID              string
	Mode               string
	APIVersion         string
	Key                string
	RequestFingerprint []byte
	RequestID          string
	LockedAt           *time.Time
	ResponseStatus     *int32
	ResponseHeaders    []byte
	ResponseBody       []byte
	CreatedAt          time.Time
}

// Completed reports whether the first request finished and stored a response to
// replay.
func (r IdempotencyRecord) Completed() bool { return r.ResponseStatus != nil }

// ClaimIdempotencyKey takes the key for a request, or does nothing if it is
// already held. It reports whether this caller won the claim. The PRIMARY KEY
// insert is the lock, so exactly one concurrent caller wins.
func (s *Store) ClaimIdempotencyKey(ctx context.Context, orgID, mode, apiVersion, key string, fingerprint []byte, requestID string) error {
	if err := s.q.ClaimIdempotencyKey(ctx, sqlcgen.ClaimIdempotencyKeyParams{
		OrgID: orgID, Mode: mode, ApiVersion: apiVersion, IdempotencyKey: key, RequestFingerprint: fingerprint, RequestID: requestID,
	}); err != nil {
		return fmt.Errorf("storage: claim idempotency key: %w", err)
	}
	return nil
}

// GetIdempotencyKey reads a key's record, or ErrNotFound if it is unclaimed.
func (s *Store) GetIdempotencyKey(ctx context.Context, orgID, mode, apiVersion, key string) (IdempotencyRecord, error) {
	row, err := s.q.GetIdempotencyKey(ctx, sqlcgen.GetIdempotencyKeyParams{OrgID: orgID, Mode: mode, ApiVersion: apiVersion, IdempotencyKey: key})
	if errors.Is(err, pgx.ErrNoRows) {
		return IdempotencyRecord{}, ErrNotFound
	}
	if err != nil {
		return IdempotencyRecord{}, fmt.Errorf("storage: get idempotency key: %w", err)
	}
	return IdempotencyRecord{
		OrgID: row.OrgID, Mode: row.Mode, APIVersion: row.ApiVersion, Key: row.IdempotencyKey, RequestFingerprint: row.RequestFingerprint,
		RequestID: row.RequestID, LockedAt: row.LockedAt, ResponseStatus: row.ResponseStatus,
		ResponseHeaders: row.ResponseHeaders, ResponseBody: row.ResponseBody, CreatedAt: row.CreatedAt,
	}, nil
}

// TakeOverStaleLock re-locks a key whose holder took it but never finished — it
// crashed after claiming, leaving a lock that would otherwise wedge every retry
// forever. cutoff is the age past which a still-held, still-unanswered lock is
// presumed abandoned. It reports whether this caller took the lock over; a live
// holder, or one that finished, is never displaced. Only the winner of the
// takeover proceeds to run the handler.
func (s *Store) TakeOverStaleLock(ctx context.Context, orgID, mode, apiVersion, key string, fingerprint []byte, requestID string, cutoff time.Time) (bool, error) {
	_, err := s.q.TakeOverStaleLock(ctx, sqlcgen.TakeOverStaleLockParams{
		OrgID: orgID, Mode: mode, ApiVersion: apiVersion, IdempotencyKey: key, RequestFingerprint: fingerprint,
		RequestID: requestID, LockedAt: &cutoff,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: take over stale idempotency lock: %w", err)
	}
	return true, nil
}

// CompleteIdempotencyKey stores the first request's response so later retries
// replay it, and clears the lock.
func (s *Store) CompleteIdempotencyKey(ctx context.Context, orgID, mode, apiVersion, key string, status int32, headers, body []byte) error {
	if err := s.q.CompleteIdempotencyKey(ctx, sqlcgen.CompleteIdempotencyKeyParams{
		OrgID: orgID, Mode: mode, ApiVersion: apiVersion, IdempotencyKey: key, ResponseStatus: &status, ResponseHeaders: headers, ResponseBody: body,
	}); err != nil {
		return fmt.Errorf("storage: complete idempotency key: %w", err)
	}
	return nil
}

// ReleaseIdempotencyKey drops a key so the same key may be tried again. It is
// used when the first request failed on the server side: a 5xx is not a
// definitive outcome, so we let the caller retry rather than caching a failure.
func (s *Store) ReleaseIdempotencyKey(ctx context.Context, orgID, mode, apiVersion, key string) error {
	if err := s.q.ReleaseIdempotencyKey(ctx, sqlcgen.ReleaseIdempotencyKeyParams{OrgID: orgID, Mode: mode, ApiVersion: apiVersion, IdempotencyKey: key}); err != nil {
		return fmt.Errorf("storage: release idempotency key: %w", err)
	}
	return nil
}

// PurgeIdempotencyKeys removes replay records older than the retention cutoff.
func (s *Store) PurgeIdempotencyKeys(ctx context.Context, cutoff time.Time) error {
	if err := s.q.PurgeIdempotencyKeys(ctx, cutoff); err != nil {
		return fmt.Errorf("storage: purge idempotency keys: %w", err)
	}
	return nil
}

// RequestLogEntry is one handled request to record.
type RequestLogEntry struct {
	ID             string
	OrgID          string
	APIKeyID       string
	Mode           string
	Method         string
	Path           string
	Status         int32
	DurationMillis int32
	IdempotencyKey string
}

// LogRequest records one handled request.
func (s *Store) LogRequest(ctx context.Context, e RequestLogEntry) error {
	if err := s.q.InsertRequestLog(ctx, sqlcgen.InsertRequestLogParams{
		ID: e.ID, OrgID: strPtr(e.OrgID), ApiKeyID: strPtr(e.APIKeyID), Mode: strPtr(e.Mode),
		Method: e.Method, Path: e.Path, Status: e.Status, DurationMs: e.DurationMillis,
		IdempotencyKey: strPtr(e.IdempotencyKey),
	}); err != nil {
		return fmt.Errorf("storage: log request %s: %w", e.ID, err)
	}
	return nil
}
