package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// PhoneSettings is how every call in a workspace works. A workspace that never
// changed them reads DefaultPhoneSettings.
type PhoneSettings struct {
	RecordCalls bool
	// HoursStart and HoursEnd bound when Shadway may call, in minutes from
	// midnight in the callee's time zone.
	HoursStart int
	HoursEnd   int
	// Weekdays is a bitmask of the days Shadway may call, bit 0 = Sunday.
	Weekdays      int
	VoiceID       string
	RetentionDays int
	UpdatedAt     *time.Time
	UpdatedBy     string
}

// DefaultPhoneSettings records with consent, calls 8 AM to 8 PM Monday to
// Friday in the callee's time, and keeps recordings and transcripts 90 days.
var DefaultPhoneSettings = PhoneSettings{
	RecordCalls: true, HoursStart: 8 * 60, HoursEnd: 20 * 60, Weekdays: 0b0111110, RetentionDays: 90,
}

// GetPhoneSettings reads a workspace's call settings, or the defaults.
func (s *Store) GetPhoneSettings(ctx context.Context, orgID, mode string) (PhoneSettings, error) {
	return phoneSettings(ctx, s.q, orgID, mode)
}

// PutPhoneSettings replaces a workspace's call settings.
func (s *Store) PutPhoneSettings(ctx context.Context, orgID, mode, actorID string, p PhoneSettings) (PhoneSettings, error) {
	row, err := s.q.UpsertPhoneSettings(ctx, sqlcgen.UpsertPhoneSettingsParams{
		OrgID: orgID, Mode: mode, RecordCalls: p.RecordCalls,
		HoursStart: int16(p.HoursStart), HoursEnd: int16(p.HoursEnd), Weekdays: int16(p.Weekdays),
		VoiceID: p.VoiceID, RetentionDays: int32(p.RetentionDays), UpdatedBy: strPtrOrNil(actorID),
	})
	if err != nil {
		return PhoneSettings{}, fmt.Errorf("storage: put phone settings: %w", err)
	}
	return phoneSettingsFromRow(row), nil
}

func phoneSettings(ctx context.Context, q *sqlcgen.Queries, orgID, mode string) (PhoneSettings, error) {
	row, err := q.GetPhoneSettings(ctx, sqlcgen.GetPhoneSettingsParams{OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultPhoneSettings, nil
	}
	if err != nil {
		return PhoneSettings{}, fmt.Errorf("storage: get phone settings: %w", err)
	}
	return phoneSettingsFromRow(row), nil
}

func phoneSettingsFromRow(row sqlcgen.PhoneSetting) PhoneSettings {
	updated := row.UpdatedAt
	return PhoneSettings{
		RecordCalls: row.RecordCalls, HoursStart: int(row.HoursStart), HoursEnd: int(row.HoursEnd),
		Weekdays: int(row.Weekdays), VoiceID: row.VoiceID, RetentionDays: int(row.RetentionDays),
		UpdatedAt: &updated, UpdatedBy: derefStr(row.UpdatedBy),
	}
}
